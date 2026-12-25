package dlna

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGENAInitialEventNotificationAndSequence(t *testing.T) {
	h, mux, _, _ := setupDLNATestEnv(t)

	type notifyEvent struct {
		Method string
		NT     string
		NTS    string
		SID    string
		SEQ    string
		Body   string
	}
	events := make(chan notifyEvent, 4)
	h.SetNotifyClient(&http.Client{
		Transport: roundTripFuncDLNA(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			events <- notifyEvent{
				Method: r.Method,
				NT:     r.Header.Get("NT"),
				NTS:    r.Header.Get("NTS"),
				SID:    r.Header.Get("SID"),
				SEQ:    r.Header.Get("SEQ"),
				Body:   string(b),
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("OK"))}, nil
		}),
	})

	// 1. Initial ContentDirectory SUBSCRIBE must dispatch SEQ: 0 with SystemUpdateID=1 and advance sub.Seq to 1.
	reqSub := httptest.NewRequest("SUBSCRIBE", "/Dlna/srv-1/contentdirectory/events", nil)
	reqSub.RemoteAddr = "192.168.1.77:51000"
	reqSub.Header.Set("CALLBACK", "<http://192.168.1.77:9090/gena>")
	recSub := httptest.NewRecorder()
	mux.ServeHTTP(recSub, reqSub)
	if recSub.Code != http.StatusOK {
		t.Fatalf("SUBSCRIBE failed: %d", recSub.Code)
	}
	sid := recSub.Header().Get("SID")
	if sid == "" {
		t.Fatal("expected non-empty SID")
	}

	select {
	case ev := <-events:
		if ev.Method != "NOTIFY" || ev.NT != "upnp:event" || ev.NTS != "upnp:propchange" || ev.SID != sid || ev.SEQ != "0" {
			t.Fatalf("unexpected initial GENA NOTIFY headers: %+v", ev)
		}
		if !strings.Contains(ev.Body, "<SystemUpdateID>1</SystemUpdateID>") {
			t.Fatalf("expected SystemUpdateID=1 in initial NOTIFY, got: %s", ev.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial SEQ: 0 GENA NOTIFY")
	}

	// 2. Renewal SUBSCRIBE must NOT emit another SEQ: 0 NOTIFY.
	reqRenew := httptest.NewRequest("SUBSCRIBE", "/Dlna/srv-1/contentdirectory/events", nil)
	reqRenew.RemoteAddr = "192.168.1.77:51000"
	reqRenew.Header.Set("SID", sid)
	recRenew := httptest.NewRecorder()
	mux.ServeHTTP(recRenew, reqRenew)
	if recRenew.Code != http.StatusOK {
		t.Fatalf("renewal SUBSCRIBE failed: %d", recRenew.Code)
	}
	select {
	case ev := <-events:
		t.Fatalf("renewal SUBSCRIBE should not emit initial NOTIFY, got %+v", ev)
	case <-time.After(60 * time.Millisecond):
	}

	// 3. Subsequent BumpSystemUpdate must dispatch SEQ: 1 with SystemUpdateID=2.
	newID := h.BumpSystemUpdate()
	if newID != 2 {
		t.Fatalf("expected SystemUpdateID=2, got %d", newID)
	}
	select {
	case ev := <-events:
		if ev.SID != sid || ev.SEQ != "1" || !strings.Contains(ev.Body, "<SystemUpdateID>2</SystemUpdateID>") {
			t.Fatalf("unexpected post-bump GENA NOTIFY: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SEQ: 1 GENA NOTIFY")
	}
}
