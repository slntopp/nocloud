package billing

import (
	"testing"

	ipb "github.com/slntopp/nocloud-proto/instances"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestPaidHostingDomain(t *testing.T) {
	inst := &ipb.Instance{
		Config: map[string]*structpb.Value{
			"domain": structpb.NewStringValue("  Marfi.BY. "),
		},
	}
	if got := paidHostingDomain(inst, "cpanel"); got != "marfi.by" {
		t.Fatalf("got %q", got)
	}
	if got := paidHostingDomain(inst, "ione"); got != "" {
		t.Fatalf("other plan: %q", got)
	}

	inst.Config["domain"] = structpb.NewStringValue("site-ab12.7min.page")
	if got := paidHostingDomain(inst, "cpanel"); got != "" {
		t.Fatalf("temp domain: %q", got)
	}

	inst.Config["domain"] = structpb.NewStringValue("marfi.by")
	inst.Data = map[string]*structpb.Value{
		"domain_taken_ticket": structpb.NewBoolValue(true),
	}
	if got := paidHostingDomain(inst, "cpanel"); got != "" {
		t.Fatalf("already ticketed: %q", got)
	}
}
