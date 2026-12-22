package billing

import (
	"testing"

	bpb "github.com/slntopp/nocloud-proto/billing"
	ipb "github.com/slntopp/nocloud-proto/instances"
	stpb "github.com/slntopp/nocloud-proto/states"
	"github.com/slntopp/nocloud/pkg/graph"
	"google.golang.org/protobuf/types/known/structpb"
)

const week = int64(7 * 24 * 60 * 60)

func unpaidProduct(after any) *bpb.Product {
	if after == nil {
		return &bpb.Product{}
	}
	v, _ := structpb.NewValue(after)
	return &bpb.Product{Meta: map[string]*structpb.Value{DeleteUnpaidAfterKey: v}}
}

func instanceIn(state stpb.NoCloudState) *ipb.Instance {
	return &ipb.Instance{State: &stpb.State{State: state}}
}

func TestUnpaidCleanupDue(t *testing.T) {
	deadline := int64(1_000_000)
	cases := []struct {
		name    string
		inst    *ipb.Instance
		product *bpb.Product
		now     int64
		want    bool
	}{
		{"suspended past the grace period", instanceIn(stpb.NoCloudState_SUSPENDED), unpaidProduct(week), deadline + week, true},
		{"suspended within the grace period", instanceIn(stpb.NoCloudState_SUSPENDED), unpaidProduct(week), deadline + week - 1, false},
		{"running though unpaid", instanceIn(stpb.NoCloudState_RUNNING), unpaidProduct(week), deadline + 2*week, false},
		{"product without the key", instanceIn(stpb.NoCloudState_SUSPENDED), unpaidProduct(nil), deadline + 2*week, false},
		{"zero turns it off", instanceIn(stpb.NoCloudState_SUSPENDED), unpaidProduct(0), deadline + 2*week, false},
		{"negative turns it off", instanceIn(stpb.NoCloudState_SUSPENDED), unpaidProduct(-1), deadline + 2*week, false},
		{"no product", instanceIn(stpb.NoCloudState_SUSPENDED), nil, deadline + 2*week, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := unpaidCleanupDue(c.inst, c.product, deadline, c.now); got != c.want {
				t.Fatalf("unpaidCleanupDue = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRenewalInvoiceDeadline(t *testing.T) {
	if got := renewalInvoiceDeadline(&bpb.Invoice{Deadline: 50, Created: 10}); got != 50 {
		t.Fatalf("with a deadline: got %d, want 50", got)
	}
	if got := renewalInvoiceDeadline(&bpb.Invoice{Created: 10}); got != 10 {
		t.Fatalf("without a deadline: got %d, want 10", got)
	}
}

func TestInstanceProductPrefersCurrentPlan(t *testing.T) {
	inst := &ipb.Instance{
		Product:     ptr("audit"),
		BillingPlan: &bpb.Plan{Uuid: "plan", Products: map[string]*bpb.Product{"audit": unpaidProduct(nil)}},
	}
	if got := deleteUnpaidAfter(instanceProduct(nil, inst)); got != 0 {
		t.Fatalf("own copy: got %d, want 0", got)
	}
	plans := map[string]*graph.BillingPlan{
		"plan": {Plan: &bpb.Plan{Uuid: "plan", Products: map[string]*bpb.Product{"audit": unpaidProduct(week)}}},
	}
	if got := deleteUnpaidAfter(instanceProduct(plans, inst)); got != week {
		t.Fatalf("current plan: got %d, want %d", got, week)
	}
}
