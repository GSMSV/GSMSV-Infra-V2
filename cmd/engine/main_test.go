package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestFakeReadyzHasFourUpChecks(t *testing.T) {
	rec := httptest.NewRecorder()
	fakeHandler("s", netip.MustParsePrefix("192.0.2.0/24")).ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))

	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"proxmox": "up", "gateway": "up", "caddy": "up", "kubernetes": "up"}
	if rec.Code != http.StatusOK || body.Status != "up" || !maps.Equal(body.Checks, want) {
		t.Fatalf("got %d %+v, want 200 up with %v", rec.Code, body, want)
	}
}
