package period

import (
	"strings"
	"time"

	pb "github.com/slntopp/nocloud-proto/billing"
	addonspb "github.com/slntopp/nocloud-proto/billing/addons"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/nocloud/periods"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	GrantedKey = "start_period_granted"
	RevokedKey = "start_period_revoked"
)

func DriverGrants(spType string) bool {
	switch strings.ToLower(strings.TrimSpace(spType)) {
	case "ione", "proxmox", "virtual", "keyweb", "cpanel", "bitrix24":
		return true
	default:
		return false
	}
}

func CreditRequired(inst *ipb.Instance, addonKinds map[string]addonspb.Kind) bool {
	plan := inst.GetBillingPlan()
	if plan == nil || plan.GetKind() != pb.PlanKind_STATIC {
		return true
	}
	product := plan.GetProducts()[inst.GetProduct()]
	if product == nil || product.GetKind() == pb.Kind_POSTPAID {
		return true
	}
	for _, res := range plan.GetResources() {
		if res.GetKind() == pb.Kind_POSTPAID {
			return true
		}
	}
	for _, id := range inst.GetAddons() {
		if addonKinds[id] == addonspb.Kind_POSTPAID {
			return true
		}
	}
	return false
}

func Grant(inst *ipb.Instance, now int64) {
	if inst.Data == nil {
		inst.Data = map[string]*structpb.Value{}
	}
	plan := inst.GetBillingPlan()
	product := plan.GetProducts()[inst.GetProduct()]
	end := prepaidUntil(now, product.GetPeriod(), product.GetPeriodKind(), inst)

	if product.GetPeriod() == 0 {
		inst.Data["last_monitoring"] = structpb.NewNumberValue(float64(now))
	} else {
		inst.Data["last_monitoring"] = structpb.NewNumberValue(float64(end))
		inst.Data["next_payment_date"] = structpb.NewNumberValue(float64(end))
	}

	for _, res := range plan.GetResources() {
		if res.GetKey() == "" {
			continue
		}
		lastKey := res.GetKey() + "_last_monitoring"
		if res.GetPeriod() == 0 {
			inst.Data[lastKey] = structpb.NewNumberValue(float64(now))
			continue
		}
		resEnd := prepaidUntil(now, res.GetPeriod(), res.GetPeriodKind(), inst)
		inst.Data[lastKey] = structpb.NewNumberValue(float64(resEnd))
		inst.Data[res.GetKey()+"_next_payment_date"] = structpb.NewNumberValue(float64(resEnd))
	}

	for _, id := range inst.GetAddons() {
		if id == "" {
			continue
		}
		key := "addon_" + id + "_last_monitoring"
		if product.GetPeriod() == 0 {
			inst.Data[key] = structpb.NewNumberValue(float64(now))
			continue
		}
		inst.Data[key] = structpb.NewNumberValue(float64(end))
	}

	inst.Data["first_payment_done"] = structpb.NewBoolValue(true)
	inst.Data[GrantedKey] = structpb.NewBoolValue(true)
}

func Rewind(data map[string]*structpb.Value, now int64) {
	if data == nil {
		return
	}
	due := float64(now - 1)
	for key, value := range data {
		if !isPaymentDateKey(key) || value.GetNumberValue() <= float64(now) {
			continue
		}
		data[key] = structpb.NewNumberValue(due)
	}
	data[GrantedKey] = structpb.NewBoolValue(false)
	data[RevokedKey] = structpb.NewBoolValue(true)
}

func AlignPaymentDate(start int64, end int64, period int64, inst *ipb.Instance) int64 {
	if period != 30*86400 {
		return end
	}
	if start <= end && inst != nil && inst.GetMeta() != nil && inst.GetMeta().Started > 0 {
		return periods.GetNextDate(start, periods.BillingMonth, inst.GetMeta().Started)
	}

	daysInMonth := func(year int, month time.Month) int {
		return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	}

	sign := 1
	if start > end {
		sign = -1
	}

	startTime := time.Unix(start, 0).In(time.UTC)
	dayStart := startTime.Day()
	daysInMonthStart := daysInMonth(startTime.Year(), startTime.Month())
	endTime := time.Unix(end, 0).In(time.UTC)

	delta := -(startTime.Day() + 1)
	if sign == 1 {
		delta = daysInMonthStart - startTime.Day() + 1
	}
	yearAfterStartDate := startTime.AddDate(0, 0, delta).Year()
	monthAfterStartDate := startTime.AddDate(0, 0, delta).Month()
	daysInMonthEnd := daysInMonth(yearAfterStartDate, monthAfterStartDate)

	if startTime.Month() == endTime.Month() {
		if sign == 1 {
			return startTime.AddDate(0, 1*sign, 0).Unix()
		}
	}

	if dayStart <= daysInMonthEnd {
		return startTime.AddDate(0, 1*sign, 0).Unix()
	}

	return startTime.AddDate(0, 1*sign, daysInMonthEnd-dayStart).Unix()
}

func prepaidUntil(now, period int64, kind pb.PeriodKind, inst *ipb.Instance) int64 {
	if period <= 0 {
		return now
	}
	end := now + period
	if kind != pb.PeriodKind_DEFAULT {
		end = AlignPaymentDate(now, end, period, inst)
	}
	return end
}

func isPaymentDateKey(key string) bool {
	return key == "last_monitoring" || key == "next_payment_date" ||
		strings.HasSuffix(key, "_last_monitoring") || strings.HasSuffix(key, "_next_payment_date")
}
