package instances

import "testing"

func TestHostingDomain(t *testing.T) {
	if got := hostingDomain("  Marfi.BY. "); got != "marfi.by" {
		t.Fatalf("got %q", got)
	}
	if got := hostingDomain("site-ab12.7min.page"); got != "site-ab12.7min.page" {
		t.Fatalf("got %q", got)
	}
}
