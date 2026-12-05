package service

import (
	"os"
	"testing"
)

// apex29: panel-domain derivation from the panel cert, used when
// webDomain is empty. The RN fullchain (public cert, copied read-only
// to /tmp for this test) must parse to its SAN domain; a CN-only cert
// must fall back to CN; garbage must yield "" (never an invented SNI).
func TestParsePanelCertDomain(t *testing.T) {
	data, err := os.ReadFile("/tmp/rn-fullchain.pem")
	if err != nil {
		t.Skipf("RN fullchain not present locally: %v", err)
	}
	if got := parsePanelCertDomain(data); got != "rack.48468192.xyz" {
		t.Fatalf("RN fullchain: got %q, want %q", got, "rack.48468192.xyz")
	}
	cnOnly, err := os.ReadFile("/tmp/cn-only-cert.pem")
	if err != nil {
		t.Fatalf("read cn-only cert: %v", err)
	}
	if got := parsePanelCertDomain(cnOnly); got != "example-panel.test" {
		t.Fatalf("CN-only: got %q, want %q", got, "example-panel.test")
	}
	if got := parsePanelCertDomain([]byte("not a cert")); got != "" {
		t.Fatalf("garbage: got %q, want empty", got)
	}
	if got := parsePanelCertDomain(nil); got != "" {
		t.Fatalf("empty: got %q, want empty", got)
	}
}
