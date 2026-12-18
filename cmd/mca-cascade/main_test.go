package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSignedArrivalRequestsOneExactTransfer(t *testing.T) {
	const account = "f1219341984203caae4cfaf44b5597fd"
	var queries atomic.Int32
	arena := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/rw/matchmaking/assignment/"+account ||
			r.Header.Get("Authorization") != "Bearer arena-token" {
			t.Errorf("unexpected assignment request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		queries.Add(1)
		_, _ = w.Write([]byte(`{"success":true,"data":{"assigned":true,"group_id":1,"room":"R17","join_target":{"host":"match.test","port":5124}}}`))
	}))
	defer arena.Close()
	requests := make(chan map[string]any, 2)
	cascade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/transfers" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer transfer-token" {
			t.Errorf("unexpected transfer request: %s %s", r.Method, r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- body
		w.WriteHeader(http.StatusAccepted)
	}))
	defer cascade.Close()
	p, err := newIntegration(settings{Listen: "127.0.0.1:9555", PluginID: "router", ProxyID: "proxy", MCAURL: arena.URL,
		CascadeURL: cascade.URL, Targets: map[string]string{"match.test:5124": "match"}},
		strings.Repeat("01", 16), "arena-token", "transfer-token")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"eventId": "event", "event": lobbyReady, "eventVersion": 1,
		"proxy":   map[string]string{"proxyId": "proxy"},
		"arrival": arrival{Session: "socket", Ref: "ref", Backend: "lobby", Room: "L", Account: account, Expires: time.Now().Add(time.Second)},
	})
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(sign bool) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/events/"+lobbyReady, strings.NewReader(string(body)))
		if sign {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			r.Header.Set(timestamp, ts)
			r.Header.Set(signature, p.sign(ts, body))
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Code
	}
	if invoke(false) != 401 || invoke(true) != 200 || invoke(true) != 200 || len(p.jobs) != 1 {
		t.Fatal("the signed arrival was not accepted exactly once")
	}
	if err := p.route(context.Background(), <-p.jobs); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || queries.Load() != 1 {
		t.Fatal("did not make exactly one query and transfer")
	}
	req := <-requests
	room, _ := req["room"].(map[string]any)
	if req["requestId"] != "mca-ref" || req["sourceSessionId"] != "socket" || req["lobbyArrivalRef"] != "ref" ||
		req["targetBackendId"] != "match" || room["code"] != "R17" {
		t.Fatalf("unexpected request: %v", req)
	}
}
