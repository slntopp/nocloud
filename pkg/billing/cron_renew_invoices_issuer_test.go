package billing

import (
	"testing"
	"time"

	pb "github.com/slntopp/nocloud-proto/billing"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/graph"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestNextRenewalBillDate_manualRenewSkipsAMonth(t *testing.T) {
	const id = "inst"
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	jan2 := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec7 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, nov2)}
	// Paid through 2 Nov, then a hand renew moved the provider expiration to 2 Jan.
	got, ok := nextRenewalBillDate(invoices, id, jan2, billingMonthSecs, nov2, dec7, renewalWindow, nil)
	if !ok {
		t.Fatal("the skipped December period should be billed")
	}
	if got != dec2 {
		t.Fatalf("bill date %s, want %s", unixDate(got), unixDate(dec2))
	}
}

func TestNextRenewalBillDate_waitsForTheWindow(t *testing.T) {
	const id = "inst"
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	nov10 := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, nov2)}
	if _, ok := nextRenewalBillDate(invoices, id, dec2, billingMonthSecs, nov2, nov10, renewalWindow, nil); ok {
		t.Fatal("2 Dec is not inside the issue window on 10 Nov")
	}
}

func TestNextRenewalBillDate_alreadyBilled(t *testing.T) {
	const id = "inst"
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec7 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, dec2)}
	if _, ok := nextRenewalBillDate(invoices, id, dec2, billingMonthSecs, dec2, dec7, renewalWindow, nil); ok {
		t.Fatal("the live expiration is already on an invoice")
	}
}

func TestNextRenewalBillDate_januaryWaitsAfterDecemberIsBilled(t *testing.T) {
	const id = "inst"
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	jan2 := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec7 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, nov2), renewalInvoice(id, dec2)}
	if _, ok := nextRenewalBillDate(invoices, id, jan2, billingMonthSecs, nov2, dec7, renewalWindow, nil); ok {
		t.Fatal("2 Jan is not inside the issue window on 7 Dec")
	}
}

func TestNextRenewalBillDate_oldHoleIsNotBackfilled(t *testing.T) {
	const id = "inst"
	may2 := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC).Unix()
	jun2 := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC).Unix()
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	jan2 := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec7 := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC).Unix()

	// May was never invoiced, but later months were. Only the gap after the
	// latest invoice is filled.
	invoices := []*graph.Invoice{renewalInvoice(id, jun2), renewalInvoice(id, nov2)}
	got, ok := nextRenewalBillDate(invoices, id, jan2, billingMonthSecs, nov2, dec7, renewalWindow, nil)
	if !ok || got != dec2 {
		t.Fatalf("got %s ok %v, want %s", unixDate(got), ok, unixDate(dec2))
	}
	if got == may2 {
		t.Fatal("an older hole must stay closed")
	}
}

func TestNextRenewalBillDate_optimaTimestamps(t *testing.T) {
	const id = "238018bf-d83d-41ac-9347-8e7ff35bfc40"
	const lastInvoice int64 = 1793577600 // 2026-11-02
	const live int64 = 1798848000        // 2027-01-02
	const want int64 = 1796169600        // 2026-12-02
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC).Unix()

	got, ok := nextRenewalBillDate([]*graph.Invoice{renewalInvoice(id, lastInvoice)}, id, live, billingMonthSecs, 0, now, renewalWindow, nil)
	if !ok || got != want {
		t.Fatalf("got %d ok %v, want %d", got, ok, want)
	}
}

func TestServiceExpirationAhead(t *testing.T) {
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	jan2 := time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC).Unix()

	ahead := &ipb.Instance{Data: map[string]*structpb.Value{
		"expiration": structpb.NewNumberValue(float64(jan2)),
	}}
	if !serviceExpirationAhead(ahead, dec2) {
		t.Fatal("provider expiration is already past the catch-up invoice")
	}
	if serviceExpirationAhead(ahead, jan2) {
		t.Fatal("invoice for the live expiration must still renew")
	}

	prepaid := &ipb.Instance{Data: map[string]*structpb.Value{
		"last_monitoring": structpb.NewNumberValue(float64(dec2)),
	}}
	if serviceExpirationAhead(prepaid, dec2) {
		t.Fatal("equal prepaid end is the period being paid")
	}
	if serviceExpirationAhead(&ipb.Instance{}, dec2) {
		t.Fatal("missing dates must not block a renew")
	}
}

func TestNextRenewalBillDate_prepaidFarAheadIsNotBackfilled(t *testing.T) {
	const id = "inst"
	nov2 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC).Unix()
	june1 := time.Date(2027, 6, 1, 3, 0, 0, 0, time.UTC).Unix()
	dec10 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, nov2)}
	if _, ok := nextRenewalBillDate(invoices, id, june1, billingMonthSecs, nov2, dec10, renewalWindow, nil); ok {
		t.Fatal("a service prepaid until June 2027 must not get a catch-up invoice")
	}
}

func TestNextRenewalBillDate_oldInvoiceDoesNotWalk(t *testing.T) {
	const id = "inst"
	july2024 := time.Date(2024, 7, 24, 13, 11, 0, 0, time.UTC).Unix()
	june2027 := time.Date(2027, 6, 1, 3, 0, 0, 0, time.UTC).Unix()
	dec10 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).Unix()

	invoices := []*graph.Invoice{renewalInvoice(id, july2024)}
	if _, ok := nextRenewalBillDate(invoices, id, june2027, billingMonthSecs, july2024, dec10, renewalWindow, nil); ok {
		t.Fatal("an old invoice must not start a daily walk toward a far prepaid date")
	}
}

func TestNextRenewalBillDate_overdueLiveDateStillBilled(t *testing.T) {
	const id = "inst"
	jan2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Unix()
	mar2 := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC).Unix()
	dec10 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC).Unix()

	got, ok := nextRenewalBillDate([]*graph.Invoice{renewalInvoice(id, jan2)}, id, mar2, billingMonthSecs, jan2, dec10, renewalWindow, nil)
	if !ok || got != mar2 {
		t.Fatalf("got %s ok %v, want the overdue live expiration %s", unixDate(got), ok, unixDate(mar2))
	}
}

func TestNextRenewalBillDate_noHistoryUsesLiveDate(t *testing.T) {
	const id = "inst"
	dec2 := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC).Unix()
	nov25 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC).Unix()

	got, ok := nextRenewalBillDate(nil, id, dec2, billingMonthSecs, dec2, nov25, renewalWindow, nil)
	if !ok || got != dec2 {
		t.Fatalf("got %d ok %v, want the live expiration", got, ok)
	}
}

func renewalInvoice(instance string, expiration int64) *graph.Invoice {
	inv := &graph.Invoice{Invoice: &pb.Invoice{Status: pb.BillingStatus_PAID}}
	inv.SetBillingData(&graph.BillingData{
		RenewalData: map[string]graph.RenewalData{
			instance: {ExpirationTs: expiration},
		},
	})
	return inv
}

func renewalWindow(now, expiringAt, period int64, _ *int64) bool {
	const days15 = int64(3600 * 24 * 15)
	const days10 = int64(3600 * 24 * 10)
	if period > days15 {
		return expiringAt-days10 < now
	}
	return expiringAt-int64(float64(period)*0.1) < now
}

func unixDate(ts int64) string {
	return time.Unix(ts, 0).UTC().Format("2006-01-02")
}
