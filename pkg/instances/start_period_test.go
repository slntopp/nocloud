package instances

import (
	"testing"
	"time"

	pb "github.com/slntopp/nocloud-proto/billing"
	addonspb "github.com/slntopp/nocloud-proto/billing/addons"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/billing/period"
	"google.golang.org/protobuf/types/known/structpb"
)

func prepaidVDS() *ipb.Instance {
	product := "VDS M"
	return &ipb.Instance{
		Uuid:    "inst",
		Product: &product,
		BillingPlan: &pb.Plan{
			Kind: pb.PlanKind_STATIC,
			Type: "ione",
			Products: map[string]*pb.Product{
				"VDS M": {Kind: pb.Kind_PREPAID, Period: 30 * 86400, PeriodKind: pb.PeriodKind_CALENDAR_MONTH, Price: -7},
			},
			Resources: []*pb.ResourceConf{
				{Key: "drive_ssd", Kind: pb.Kind_PREPAID, Period: 30 * 86400, PeriodKind: pb.PeriodKind_CALENDAR_MONTH},
				{Key: "ips_public", Kind: pb.Kind_PREPAID, Period: 30 * 86400, PeriodKind: pb.PeriodKind_CALENDAR_MONTH},
			},
		},
	}
}

func TestApplyAdminStartPeriodGrantsPrepaidIone(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 3, 16, 0, time.UTC).Unix()
	inst := prepaidVDS()
	if !applyAdminStartPeriod(inst, "ione", nil, now) {
		t.Fatal("prepaid ione start should open the period")
	}
	if !inst.Data[period.GrantedKey].GetBoolValue() {
		t.Fatal("granted flag was not set")
	}
	if got := int64(inst.Data["last_monitoring"].GetNumberValue()); got <= now {
		t.Fatalf("last_monitoring = %d, want a date after %d", got, now)
	}
	if got := int64(inst.Data["drive_ssd_last_monitoring"].GetNumberValue()); got <= now {
		t.Fatalf("drive last_monitoring = %d, want a date after %d", got, now)
	}
	if !inst.Data["first_payment_done"].GetBoolValue() {
		t.Fatal("first_payment_done was not set")
	}
}

func TestApplyAdminStartPeriodSkipsOtherDriversAndPostpaid(t *testing.T) {
	now := time.Now().Unix()
	ovh := prepaidVDS()
	if applyAdminStartPeriod(ovh, "ovh", nil, now) {
		t.Fatal("ovh keeps the balance credit and must not be stamped here")
	}
	if ovh.Data != nil {
		t.Fatal("ovh instance data was changed")
	}

	postpaid := prepaidVDS()
	postpaid.BillingPlan.Products["VDS M"].Kind = pb.Kind_POSTPAID
	if applyAdminStartPeriod(postpaid, "ione", nil, now) {
		t.Fatal("postpaid product should still be billed by the driver")
	}

	withAddon := prepaidVDS()
	withAddon.Addons = []string{"backup"}
	if applyAdminStartPeriod(withAddon, "ione", map[string]addonspb.Kind{"backup": addonspb.Kind_POSTPAID}, now) {
		t.Fatal("postpaid addon should still be billed by the driver")
	}
}

func TestApplyAdminStartPeriodDoesNotExtendAnOpenPeriod(t *testing.T) {
	now := time.Now().Unix()
	inst := prepaidVDS()
	inst.Data = map[string]*structpb.Value{
		period.GrantedKey: structpb.NewBoolValue(true),
		"last_monitoring": structpb.NewNumberValue(float64(now + 100)),
	}
	if applyAdminStartPeriod(inst, "ione", nil, now) {
		t.Fatal("a period opened by the invoice must stay as it is")
	}
	if got := int64(inst.Data["last_monitoring"].GetNumberValue()); got != now+100 {
		t.Fatalf("last_monitoring moved to %d", got)
	}
}
