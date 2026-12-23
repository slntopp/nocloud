package billing

import (
	"testing"

	pb "github.com/slntopp/nocloud-proto/billing"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"google.golang.org/protobuf/types/known/structpb"
)

func autoInvoice(t pb.ActionType, st pb.BillingStatus, instances ...string) *pb.Invoice {
	return &pb.Invoice{
		Type: t, Status: st, Instances: instances,
		Meta: map[string]*structpb.Value{"auto_created": structpb.NewBoolValue(true)},
	}
}

func TestInvoiceOfDeletedInstances(t *testing.T) {
	del := statuspb.NoCloudStatus_DEL
	up := statuspb.NoCloudStatus_UP
	renewal := pb.ActionType_INSTANCE_RENEWAL
	start := pb.ActionType_INSTANCE_START
	unpaid := pb.BillingStatus_UNPAID
	manual := autoInvoice(renewal, unpaid, "a")
	manual.Meta = nil

	cases := []struct {
		name   string
		inv    *pb.Invoice
		status map[string]statuspb.NoCloudStatus
		want   bool
	}{
		{"renewal of a deleted service", autoInvoice(renewal, unpaid, "a"), map[string]statuspb.NoCloudStatus{"a": del}, true},
		{"start of a deleted service", autoInvoice(start, unpaid, "a"), map[string]statuspb.NoCloudStatus{"a": del}, true},
		{"all of several deleted", autoInvoice(renewal, unpaid, "a", "b"), map[string]statuspb.NoCloudStatus{"a": del, "b": del}, true},
		{"one of several still there", autoInvoice(renewal, unpaid, "a", "b"), map[string]statuspb.NoCloudStatus{"a": del, "b": up}, false},
		{"service still there", autoInvoice(renewal, unpaid, "a"), map[string]statuspb.NoCloudStatus{"a": up}, false},
		{"service not found", autoInvoice(renewal, unpaid, "a"), map[string]statuspb.NoCloudStatus{}, false},
		{"already paid", autoInvoice(renewal, pb.BillingStatus_PAID, "a"), map[string]statuspb.NoCloudStatus{"a": del}, false},
		{"made by hand", manual, map[string]statuspb.NoCloudStatus{"a": del}, false},
		{"a balance top-up", autoInvoice(pb.ActionType_BALANCE, unpaid, "a"), map[string]statuspb.NoCloudStatus{"a": del}, false},
		{"no services", autoInvoice(renewal, unpaid), map[string]statuspb.NoCloudStatus{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := invoiceOfDeletedInstances(c.inv, c.status); got != c.want {
				t.Fatalf("invoiceOfDeletedInstances = %v, want %v", got, c.want)
			}
		})
	}
}
