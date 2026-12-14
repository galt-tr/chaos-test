package arcade

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A server that stalls before its headers must not outlast the setup context: the step's
// deadline and Abort have to free the scenario engine.
func TestListenSSESetupCancelUnblocksStalledServer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	setup, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := ListenSSE(setup, context.Background(), srv.URL, "tok"); err == nil {
		t.Fatal("want an error from a server that never answers")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("ListenSSE returned after %v, want it bounded by the setup context", d)
	}
}

// Arcade flushes headers before registering the subscriber, so headers alone are not readiness:
// ListenSSE must wait for the first body line.
func TestListenSSEWaitsForFirstBodyLine(t *testing.T) {
	const delay = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(delay) // registration happens here
		fmt.Fprint(w, ": keepalive\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	start := time.Now()
	l, err := ListenSSE(context.Background(), context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if d := time.Since(start); d < delay {
		t.Fatalf("ListenSSE returned after %v, before the first body line at %v", d, delay)
	}
}

// The setup context only bounds connecting: the stream keeps recording after it ends.
func TestListenSSEStreamOutlivesSetup(t *testing.T) {
	more := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, ": keepalive\n\n")
		w.(http.Flusher).Flush()
		<-more
		fmt.Fprint(w, "event: status\ndata: {\"txid\":\"aa\",\"txStatus\":\"RECEIVED\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	setup, cancel := context.WithCancel(context.Background())
	l, err := ListenSSE(setup, context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cancel()
	close(more)
	deadline := time.Now().Add(2 * time.Second)
	for !l.Seen("aa", StatusReceived) {
		if time.Now().After(deadline) {
			t.Fatal("frame after setup ended was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSSEListenerBefore(t *testing.T) {
	l := &SSEListener{frames: []SSEFrame{
		{TxID: "a", Status: StatusAcceptedByNetwork},
		{TxID: "a", Status: StatusReceived},
		{TxID: "b", Status: StatusReceived},
		{TxID: "b", Status: StatusAcceptedByNetwork},
		{TxID: "c", Status: StatusReceived},
	}}
	for _, c := range []struct {
		txid string
		want bool
	}{{"a", false}, {"b", true}, {"c", false}} {
		if got := l.Before(c.txid, StatusReceived, StatusAcceptedByNetwork); got != c.want {
			t.Errorf("Before(%s) = %v, want %v", c.txid, got, c.want)
		}
	}
}

func TestDecodeTxRecordFieldPresence(t *testing.T) {
	for _, c := range []struct {
		body    string
		present bool
	}{
		{`{"txid":"a"}`, false},
		{`{"txid":"a","nextRetryAt":null,"merkleRegisteredAt":null}`, true},
		{`{"txid":"a","nextRetryAt":"","merkleRegisteredAt":""}`, true},
		{`{"txid":"a","nextRetryAt":"0001-01-01T00:00:00Z","merkleRegisteredAt":"2026-01-01T00:00:00Z"}`, true},
	} {
		rec, err := decodeTxRecord([]byte(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if rec.NextRetryAtPresent != c.present || rec.MerkleRegisteredAtPresent != c.present {
			t.Errorf("%s: present = %v/%v, want %v", c.body, rec.NextRetryAtPresent, rec.MerkleRegisteredAtPresent, c.present)
		}
	}
}
