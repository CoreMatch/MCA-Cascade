package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	mca "github.com/CoreMatch/MCA-Cascade"
)

const (
	lobbyReady = "player.lobby_ready"
	timestamp  = "X-Cascade-Timestamp"
	signature  = "X-Cascade-Signature"
)

type settings struct {
	Listen     string            `json:"listen"`
	PluginID   string            `json:"pluginId"`
	ProxyID    string            `json:"proxyId"`
	CascadeURL string            `json:"cascadeURL"`
	MCAURL     string            `json:"mcaURL"`
	TimeoutMS  int               `json:"timeoutMS"`
	Targets    map[string]string `json:"targets"`
}

type arrival struct {
	Session string    `json:"sourceSessionId"`
	Ref     string    `json:"lobbyArrivalRef"`
	Backend string    `json:"backendId"`
	Room    string    `json:"roomCode"`
	Account string    `json:"coreAccountUuid"`
	Expires time.Time `json:"expiresAt"`
}

type integration struct {
	settings
	secret   []byte
	token    string
	mca      *mca.HTTPClient
	decision mca.Config
	http     *http.Client
	jobs     chan arrival
	mu       sync.Mutex
	seen     map[string]time.Time
}

func newIntegration(cfg settings, signing, mcaToken, transferToken string) (*integration, error) {
	raw, err := hex.DecodeString(signing)
	root, urlErr := url.Parse(cfg.CascadeURL)
	if err != nil || len(raw) < 16 || urlErr != nil || root.Hostname() == "" ||
		(root.Scheme != "http" && root.Scheme != "https") || root.User != nil || root.RawQuery != "" || root.Fragment != "" ||
		cfg.Listen == "" || cfg.PluginID == "" || cfg.ProxyID == "" || strings.TrimSpace(transferToken) == "" {
		return nil, errors.New("invalid Cascade plugin configuration")
	}
	timeout := time.Duration(cfg.TimeoutMS) * time.Millisecond
	if timeout == 0 {
		timeout = mca.DefaultQueryTimeout
	}
	if timeout < 0 || timeout > 10*time.Second || len(cfg.Targets) == 0 {
		return nil, errors.New("invalid matchmaking query timeout or target map")
	}
	decision := mca.Config{BaseURL: cfg.MCAURL, Token: mcaToken, Timeout: timeout, Targets: cfg.Targets}
	if err := decision.Validate(); err != nil {
		return nil, err
	}
	return &integration{
		settings: cfg, secret: raw, token: transferToken, decision: decision,
		mca:  mca.NewHTTPClient(cfg.MCAURL, mcaToken, timeout),
		http: &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		jobs: make(chan arrival, 128), seen: make(map[string]time.Time),
	}, nil
}

func (p *integration) sign(ts string, body []byte) string {
	mac := hmac.New(sha256.New, p.secret)
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func (p *integration) reply(w http.ResponseWriter, code int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "encoding failure", http.StatusInternalServerError)
		return
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	w.Header().Set(timestamp, ts)
	w.Header().Set(signature, p.sign(ts, body))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func (p *integration) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	ts := r.Header.Get(timestamp)
	seconds, tsErr := strconv.ParseInt(ts, 10, 64)
	skew := time.Now().Unix() - seconds
	if err != nil || tsErr != nil || skew < -300 || skew > 300 ||
		!hmac.Equal([]byte(r.Header.Get(signature)), []byte(p.sign(ts, body))) {
		p.reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/manifest" && len(body) == 0:
		p.reply(w, http.StatusOK, map[string]any{
			"schema": "cascade-plugin/manifest", "protocol": "cascade-plugin/v1", "id": p.PluginID, "version": "1",
			"events": map[string]any{lobbyReady: map[string]any{"versions": []int{1}}},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/events/"+lobbyReady:
		p.receive(w, body)
	default:
		p.reply(w, http.StatusNotFound, map[string]string{"error": "unknown endpoint"})
	}
}

func (p *integration) receive(w http.ResponseWriter, body []byte) {
	var event struct {
		ID      string `json:"eventId"`
		Name    string `json:"event"`
		Version int    `json:"eventVersion"`
		Proxy   struct {
			ID string `json:"proxyId"`
		} `json:"proxy"`
		Arrival arrival `json:"arrival"`
	}
	now := time.Now()
	if json.Unmarshal(body, &event) != nil || event.ID == "" || event.Name != lobbyReady || event.Version != 1 ||
		event.Proxy.ID != p.ProxyID || event.Arrival.Session == "" || event.Arrival.Ref == "" || event.Arrival.Backend == "" ||
		event.Arrival.Room == "" || event.Arrival.Account == "" || event.Arrival.Expires.After(now.Add(35*time.Second)) {
		p.reply(w, http.StatusBadRequest, map[string]string{"error": "invalid arrival"})
		return
	}
	if event.Arrival.Expires.After(now) {
		p.mu.Lock()
		for ref, expiry := range p.seen {
			if !expiry.After(now) {
				delete(p.seen, ref)
			}
		}
		if _, seen := p.seen[event.Arrival.Ref]; !seen && len(p.seen) < 4096 {
			select {
			case p.jobs <- event.Arrival:
				p.seen[event.Arrival.Ref] = event.Arrival.Expires
			default:
				log.Print("matchmaking queue is full")
			}
		}
		p.mu.Unlock()
	}
	p.reply(w, http.StatusOK, struct{}{})
}

func (p *integration) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-p.jobs:
			if err := p.route(ctx, job); err != nil {
				log.Printf("matchmaking route failed: %v", err)
			}
		}
	}
}

func (p *integration) route(ctx context.Context, event arrival) error {
	ctx, cancel := context.WithDeadline(ctx, event.Expires)
	defer cancel()
	if ctx.Err() != nil {
		return nil
	}
	assignment, err := p.mca.QueryCoreAccount(ctx, event.Account)
	if err != nil {
		return errors.New("assignment lookup unavailable")
	}
	decision := mca.Decide(p.decision, assignment)
	if decision.Outcome != mca.OutcomeRoute || decision.BackendID == event.Backend {
		return nil
	}
	body := map[string]any{"requestId": "mca-" + event.Ref, "sourceSessionId": event.Session,
		"lobbyArrivalRef": event.Ref, "targetBackendId": decision.BackendID}
	if assignment.Room != "" {
		body["room"] = map[string]string{"code": assignment.Room}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for range 2 {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.CascadeURL, "/")+"/api/transfers", bytes.NewReader(raw))
		if err != nil {
			return err
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+p.token)
		response, err := p.http.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		io.Copy(io.Discard, io.LimitReader(response.Body, 8192))
		_ = response.Body.Close()
		switch response.StatusCode {
		case http.StatusAccepted:
			return nil
		case http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable:
			return nil
		default:
			return fmt.Errorf("Cascade rejected matchmaking transfer with HTTP %d", response.StatusCode)
		}
	}
	return errors.New("Cascade transfer endpoint unavailable")
}

func main() {
	path := flag.String("config", "mca-cascade.json", "plugin configuration file")
	flag.Parse()
	data, err := os.ReadFile(*path)
	if err != nil {
		log.Fatal(err)
	}
	var cfg settings
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatal(err)
	}
	p, err := newIntegration(cfg, os.Getenv("MCA_CASCADE_SIGNING_KEY"), os.Getenv("MCA_CASCADE_ASSIGNMENT_TOKEN"), os.Getenv("MCA_CASCADE_TRANSFER_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for range 4 {
		go p.run(ctx)
	}
	server := &http.Server{Addr: cfg.Listen, Handler: p, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8 << 10}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
