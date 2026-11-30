package billing

import (
	"testing"
	"time"

	pb "github.com/slntopp/nocloud-proto/billing"
	addonspb "github.com/slntopp/nocloud-proto/billing/addons"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/nocloud/periods"
)

func prepaidInstance() *ipb.Instance {
	return &ipb.Instance{
		Product: strPtr("vds"),
		Addons:  []string{"backup"},
		BillingPlan: &pb.Plan{
			Kind: pb.PlanKind_STATIC,
			Products: map[string]*pb.Product{
				"vds": {Kind: pb.Kind_PREPAID, Period: 30 * 86400, PeriodKind: pb.PeriodKind_CALENDAR_MONTH},
			},
			Resources: []*pb.ResourceConf{
				{Key: "drive_ssd", Kind: pb.Kind_PREPAID, Period: 30 * 86400, PeriodKind: pb.PeriodKind_CALENDAR_MONTH},
				{Key: "setup", Kind: pb.Kind_PREPAID, Period: 0},
			},
		},
	}
}

func TestDriverGrantsStartPeriod(t *testing.T) {
	for _, driver := range []string{"ione", "Proxmox", "virtual", "keyweb", "cpanel", "bitrix24"} {
		if !driverGrantsStartPeriod(driver) {
			t.Errorf("%s should grant the period", driver)
		}
	}
	for _, driver := range []string{"ovh", "opensrs", "openai", "", "empty"} {
		if driverGrantsStartPeriod(driver) {
			t.Errorf("%s should keep the balance credit", driver)
		}
	}
}

func TestStartCreditRequired(t *testing.T) {
	prepaid := map[string]addonspb.Kind{"backup": addonspb.Kind_PREPAID}
	if startCreditRequired(prepaidInstance(), prepaid) {
		t.Fatal("static prepaid plan should grant the period")
	}

	dynamic := prepaidInstance()
	dynamic.BillingPlan.Kind = pb.PlanKind_DYNAMIC
	if !startCreditRequired(dynamic, prepaid) {
		t.Fatal("dynamic plan should keep the credit")
	}

	postpaid := prepaidInstance()
	postpaid.BillingPlan.Products["vds"].Kind = pb.Kind_POSTPAID
	if !startCreditRequired(postpaid, prepaid) {
		t.Fatal("postpaid product should keep the credit")
	}

	res := prepaidInstance()
	res.BillingPlan.Resources[0].Kind = pb.Kind_POSTPAID
	if !startCreditRequired(res, prepaid) {
		t.Fatal("postpaid resource should keep the credit")
	}

	if !startCreditRequired(prepaidInstance(), map[string]addonspb.Kind{"backup": addonspb.Kind_POSTPAID}) {
		t.Fatal("postpaid addon should keep the credit")
	}

	if !startCreditRequired(&ipb.Instance{}, prepaid) {
		t.Fatal("missing plan should keep the credit")
	}
}

func TestGrantAndRewindStartPeriod(t *testing.T) {
	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).Unix()
	inst := prepaidInstance()
	grantStartPeriod(inst, now)

	end := alignPaymentDate(now, now+30*86400, 30*86400, inst)
	if got := int64(inst.Data["last_monitoring"].GetNumberValue()); got != end {
		t.Fatalf("last_monitoring = %d, want %d", got, end)
	}
	if got := int64(inst.Data["next_payment_date"].GetNumberValue()); got != end {
		t.Fatalf("next_payment_date = %d, want %d", got, end)
	}
	if got := int64(inst.Data["drive_ssd_last_monitoring"].GetNumberValue()); got != end {
		t.Fatalf("drive last = %d, want %d", got, end)
	}
	if got := int64(inst.Data["drive_ssd_next_payment_date"].GetNumberValue()); got != end {
		t.Fatalf("drive next = %d, want %d", got, end)
	}
	if got := int64(inst.Data["setup_last_monitoring"].GetNumberValue()); got != now {
		t.Fatalf("one-time resource marker = %d, want %d", got, now)
	}
	if _, ok := inst.Data["setup_next_payment_date"]; ok {
		t.Fatal("one-time resource should not get a next payment date")
	}
	if got := int64(inst.Data["addon_backup_last_monitoring"].GetNumberValue()); got != end {
		t.Fatalf("addon last = %d, want %d", got, end)
	}
	if !inst.Data["first_payment_done"].GetBoolValue() || !inst.Data[startPeriodGrantedKey].GetBoolValue() {
		t.Fatal("grant flags were not set")
	}

	rewindStartPeriod(inst.Data, now+10)
	due := now + 10 - 1
	if got := int64(inst.Data["last_monitoring"].GetNumberValue()); got != int64(due) {
		t.Fatalf("rewound last_monitoring = %d, want %d", got, due)
	}
	if got := int64(inst.Data["setup_last_monitoring"].GetNumberValue()); got != now {
		t.Fatalf("one-time marker moved on rewind: %d", got)
	}
	if inst.Data[startPeriodGrantedKey].GetBoolValue() {
		t.Fatal("granted flag should be cleared")
	}
	if !inst.Data[startPeriodRevokedKey].GetBoolValue() {
		t.Fatal("revoked flag should be set so a stale monitoring snapshot cannot restore the period")
	}
	if !inst.Data["first_payment_done"].GetBoolValue() {
		t.Fatal("first_payment_done should stay set so the driver does not open the period again")
	}
}

func TestAlignPaymentDateMatchesDriver(t *testing.T) {
	start := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC).Unix()
	period := int64(30 * 86400)
	got := alignPaymentDate(start, start+period, period, nil)
	want := time.Date(2026, 2, 15, 10, 0, 0, 0, time.UTC).Unix()
	if got != want {
		t.Fatalf("calendar month = %d, want %d", got, want)
	}

	plain := alignPaymentDate(start, start+86400, 86400, nil)
	if plain != start+86400 {
		t.Fatalf("non-month period = %d, want %d", plain, start+86400)
	}

	inst := &ipb.Instance{Meta: &ipb.InstanceMeta{Started: start}}
	if got, want := alignPaymentDate(start, start+period, period, inst), periods.GetNextDate(start, periods.BillingMonth, start); got != want {
		t.Fatalf("started cycle = %d, want %d", got, want)
	}
}

func strPtr(s string) *string { return &s }
