package billing

import (
	"testing"
	"time"

	pb "github.com/slntopp/nocloud-proto/billing"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/graph"
)

// renewalWindowForced is the cron's rule: a forced date wins over the window.
func renewalWindowForced(now, expiringAt, period int64, forced *int64) bool {
	if forced != nil && *forced > 0 {
		return *forced < now
	}
	return renewalWindow(now, expiringAt, period, nil)
}

// A trial ends 29 Dec and its first invoice is forced for 27 Dec. On the
// first day of the trial the customer renews by hand and pays: the scan is
// paid until 29 Jan. On 27 Dec the forced date must not bill February.
func TestForcedTrialInvoiceAfterManualRenew(t *testing.T) {
	const id = "inst"
	trialEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC).Unix()
	paidUntil := time.Date(2027, 1, 29, 0, 0, 0, 0, time.UTC).Unix()
	forced := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC).Unix()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC).Unix()
	invoices := []*graph.Invoice{renewalInvoice(id, trialEnd)}

	// Before the fix the forced date was still there and billed the next period.
	if got, ok := nextRenewalBillDate(invoices, id, paidUntil, billingMonthSecs, 0, now, renewalWindowForced, &forced); !ok || got != paidUntil {
		t.Fatalf("with the forced date left: got %s ok=%v, want %s", unixDate(got), ok, unixDate(paidUntil))
	}
	// Cleared by the manual renewal, the usual window applies: nothing yet.
	zero := int64(0)
	if got, ok := nextRenewalBillDate(invoices, id, paidUntil, billingMonthSecs, 0, now, renewalWindowForced, &zero); ok {
		t.Fatalf("after the manual renewal nothing is due on 27 Dec, got %s", unixDate(got))
	}
}

func TestForcedRenewInvoiceSettled(t *testing.T) {
	forced := int64(100)
	withForced := &ipb.Instance{Meta: &ipb.InstanceMeta{NextForcedRenewInvoice: &forced}}
	unpaid := &pb.Invoice{Status: pb.BillingStatus_UNPAID}

	if !forcedRenewInvoiceSettled(withForced, unpaid) {
		t.Fatal("a real renewal invoice settles a pending forced date")
	}
	if forcedRenewInvoiceSettled(withForced, &pb.Invoice{Status: pb.BillingStatus_DRAFT}) {
		t.Fatal("a draft does not settle it")
	}
	if forcedRenewInvoiceSettled(&ipb.Instance{}, unpaid) {
		t.Fatal("nothing to settle without a forced date")
	}
	zero := int64(0)
	if forcedRenewInvoiceSettled(&ipb.Instance{Meta: &ipb.InstanceMeta{NextForcedRenewInvoice: &zero}}, unpaid) {
		t.Fatal("a cleared forced date is nothing to settle")
	}
	if forcedRenewInvoiceSettled(withForced, nil) {
		t.Fatal("no invoice settles nothing")
	}
}
