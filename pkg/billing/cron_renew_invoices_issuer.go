package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/arangodb/go-driver"
	pb "github.com/slntopp/nocloud-proto/billing"
	dpb "github.com/slntopp/nocloud-proto/drivers/instance/vanilla"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud-proto/services"
	"github.com/slntopp/nocloud-proto/states"
	"github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud/periods"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type accountPool struct {
	Account        graph.Account
	Instances      []*ipb.Instance
	Invoices       []*graph.Invoice
	InstExpRecords map[string][]*dpb.ExpirationRecord
}

const InstanceConfigAutoRenewKey = "auto_renew"
const InstanceConfigInvoiceBasedKey = "invoice_based"

func (s *BillingServiceServer) InvoiceExpiringInstancesCronJob(ctx context.Context, log *zap.Logger) {
	log = log.Named("InvoicesIssuer")
	log.Info("Starting Invoice Expiring Instances Cron Job")

	var (
		errs     int
		warns    int
		gotPanic bool
		started  bool
		preErrs  int
		preWarns int
		created  int
	)

	accountPools := map[string]*accountPool{}
	invoices := make([]*graph.Invoice, 0)
	const days15 = int64(3600 * 24 * 15)
	const days10 = int64(3600 * 24 * 10)
	invConf := MakeInvoicesConf(log, &s.settingsClient)
	currConf := MakeCurrencyConf(log, &s.settingsClient)
	var expiringPercentage = 0.9
	if invConf.IssueRenewalInvoiceAfter > 0 && invConf.IssueRenewalInvoiceAfter <= 1 {
		expiringPercentage = invConf.IssueRenewalInvoiceAfter
	} else {
		log.Warn("Wrong expiring percentage in config. Using default value", zap.Float64("percentage", expiringPercentage))
	}
	isExpiring := func(now, expiringAt, period int64, forcedDate *int64) bool {
		if forcedDate != nil && *forcedDate > 0 {
			return *forcedDate < now
		}
		if period > days15 {
			return (expiringAt - days10) < now
		}
		return (expiringAt - int64(float64(period)*(1.0-expiringPercentage))) < now
	}

	list, err := s.services.List(ctx, schema.ROOT_ACCOUNT_KEY, &services.ListRequest{})
	if err != nil {
		log.Error("Error getting services", zap.Error(err))
		preErrs++
		goto end
	}
	log.Debug("Got list of services", zap.Any("count", len(list.Result)))

	for _, srv := range list.Result {
		for _, ig := range srv.GetInstancesGroups() {
			for _, inst := range ig.GetInstances() {
				log := log.With(zap.String("instance", inst.GetUuid()))
				if inst.GetProduct() == "" {
					continue
				}
				if inst.GetConfig()[InstanceConfigAutoRenewKey].GetBoolValue() {
					continue
				}
				acc, err := s.instances.GetInstanceOwner(ctx, inst.GetUuid())
				if err != nil {
					log.Error("Error getting instance owner", zap.Error(err))
					preErrs++
					continue
				}
				instId := driver.NewDocumentID(schema.INSTANCES_COL, inst.GetUuid()).String()
				spResp, err := s.instances.GetGroup(ctx, instId)
				if err != nil {
					log.Error("Error getting instance group and sp", zap.Error(err))
					preErrs++
					continue
				}
				if spResp.SP == nil || spResp.Group == nil {
					log.Error("Error getting instance group and sp. Nil values", zap.Error(err))
					preErrs++
					continue
				}
				if accountPools[acc.GetUuid()] == nil {
					accountPools[acc.GetUuid()] = &accountPool{
						Account:        acc,
						Instances:      []*ipb.Instance{},
						Invoices:       []*graph.Invoice{},
						InstExpRecords: map[string][]*dpb.ExpirationRecord{},
					}
				}
				accountPools[acc.GetUuid()].Instances = append(accountPools[acc.GetUuid()].Instances, inst)
				client, ok := s.drivers[ig.GetType()]
				if !ok {
					log.Error("Driver not found", zap.String("type", ig.GetType()))
					preErrs++
					continue
				}
				expResp, err := client.GetExpiration(ctx, &dpb.GetExpirationRequest{Instance: inst, ServicesProvider: spResp.SP})
				if err != nil {
					log.Error("Error getting instance expirations", zap.Error(err))
					preErrs++
					continue
				}
				accountPools[acc.GetUuid()].InstExpRecords[inst.GetUuid()] = expResp.GetRecords()
			}
		}
	}

	invoices, err = s.invoices.List(ctx, "")
	if err != nil {
		log.Error("Error listing invoices", zap.Error(err))
		preErrs++
		goto end
	}
	for _, inv := range invoices {
		if inv.GetAccount() == "" {
			log.Warn("Not linked invoice found", zap.String("uuid", inv.GetUuid()))
			preWarns++
			continue
		}
		if accountPools[inv.GetAccount()] == nil {
			acc, err := s.accounts.Get(ctx, inv.GetAccount())
			if err != nil {
				log.Error("Error getting account for invoice list", zap.Error(err))
				preErrs++
				continue
			}
			accountPools[inv.GetAccount()] = &accountPool{
				Account:        acc,
				Instances:      []*ipb.Instance{},
				Invoices:       []*graph.Invoice{},
				InstExpRecords: map[string][]*dpb.ExpirationRecord{},
			}
		}
		accountPools[inv.GetAccount()].Invoices = append(accountPools[inv.GetAccount()].Invoices, inv)
	}

	started = true
	for _, pool := range accountPools {
		ok, _errs, _warns := s.processAccountRenewalInvoices(ctx, log, invConf.CreateRenewalInvoicesAsDraft, pool, isExpiring, currConf.Currency)
		if _errs < 0 || _warns < 0 {
			gotPanic = true
			continue
		}
		errs += _errs
		warns += _warns
		if ok {
			created++
		}
	}

end:
	// Too lazy to watch logs, so just look at final result to see if everything is ok
	var conclusion string
	var preConclusion string
	if preErrs > 0 {
		preConclusion = "ERRORS"
	} else if preWarns > 0 {
		preConclusion = "WARNS"
	} else {
		preConclusion = "OK"
	}
	if !started {
		conclusion = "DIDN'T EVEN STARTED"
	} else if gotPanic {
		conclusion = "PANIC"
	} else if errs > 0 {
		conclusion = "ERRORS"
	} else if warns > 0 {
		conclusion = "OK"
	} else {
		conclusion = "PERFECT"
	}
	result := fmt.Sprintf("Invoices Cron Job Result - Initialization [%s] Processing [%s]: %d errors, %d warnings, %d init_errors, %d init_warns. Created %d invoices.", preConclusion, conclusion, errs, warns, preErrs, preWarns, created)
	if gotPanic {
		result += " GOT PANIC IN PROCESSING!"
	}
	log.Info(result, zap.Int("errs", errs), zap.Int("warns", warns), zap.Bool("got_panic", gotPanic), zap.Int("init_errs", preErrs), zap.Int("init_warns", preWarns))
}

type instanceExpData struct {
	Instance *ipb.Instance
	ExpireAt int64
	Period   int64
}

func (s *BillingServiceServer) processAccountRenewalInvoices(ctx context.Context, log *zap.Logger, asDraft bool, data *accountPool, isExp func(now, expiringAt, period int64, forcedDate *int64) bool, defCurr *pb.Currency) (created bool, errCount int, warnsCount int) {
	log = log.Named("ProcessAccount").With(zap.String("account", data.Account.GetUuid()))
	defer func(errs *int, warns *int) {
		if err := recover(); err != nil {
			log.Error("Recovered from panic", zap.Error(fmt.Errorf("%v", err)))
			*errs = -1
			*warns = -1
		}
	}(&errCount, &warnsCount)

	expData := make([]*instanceExpData, 0)
	instances := filterInstances(data.Instances)
	for _, inst := range instances {
		product, ok := inst.GetBillingPlan().GetProducts()[inst.GetProduct()]
		if !ok {
			log.Warn("Product not found for instance", zap.String("product", inst.GetProduct()), zap.String("instance", inst.GetUuid()))
			warnsCount++
			continue
		}
		var expires int64
		var period int64
		for _, rec := range data.InstExpRecords[inst.GetUuid()] {
			if rec.Product != "" {
				expires = rec.Expires
				period = rec.Period
				break
			}
		}
		if expires == 0 {
			log.Warn("No expiration record found for instance product", zap.String("product", inst.GetProduct()), zap.String("instance", inst.GetUuid()))
			warnsCount++
			continue
		}
		if product.GetKind() == pb.Kind_POSTPAID {
			expires += period
		}
		if product.GetPeriod() != period {
			log.Error("Product period mismatch", zap.String("product", inst.GetProduct()), zap.String("instance", inst.GetUuid()))
			errCount++
			continue
		}

		var forcedDate *int64
		var started int64
		if inst.Meta != nil {
			forcedDate = inst.Meta.NextForcedRenewInvoice
			started = inst.Meta.Started
		}

		billAt, ok := nextRenewalBillDate(filterInvoices(data.Invoices), inst.GetUuid(), expires, period, started, time.Now().Unix(), isExp, forcedDate)
		if !ok {
			continue
		}

		expData = append(expData, &instanceExpData{
			Instance: inst,
			ExpireAt: billAt,
			Period:   period,
		})
	}

	if err := s.createRenewalInvoice(ctx, log, asDraft, &data.Account, expData, defCurr); err != nil {
		if !errors.Is(err, errNothingToRenew) {
			log.Error("Error creating renewal invoice", zap.Error(err))
			errCount++
		}
		return false, errCount, warnsCount
	}

	return true, errCount, warnsCount
}

var errNothingToRenew = fmt.Errorf("nothing to renew")

func (s *BillingServiceServer) createRenewalInvoice(ctx context.Context, log *zap.Logger, asDraft bool, _acc *graph.Account, data []*instanceExpData, defCurr *pb.Currency) error {
	now := time.Now().Unix()

	acc, err := s.accounts.GetAccountOrOwnerAccountIfPresent(ctx, _acc.GetUuid())
	if err != nil {
		log.Error("Error getting instance owner when getting subaccount", zap.Error(err))
		return fmt.Errorf("error getting instance owner: %w", err)
	}

	if acc.Currency == nil {
		acc.Currency = defCurr
	}
	rate, _, err := s.currencies.GetExchangeRate(ctx, defCurr, acc.Currency)
	if err != nil {
		log.Error("Error getting exchange rate", zap.Error(err))
		return fmt.Errorf("error getting exchange rate: %w", err)
	}

	tax := acc.GetTaxRate()

	inv := &graph.Invoice{
		Invoice: &pb.Invoice{
			Status:    pb.BillingStatus_UNPAID,
			Items:     []*pb.Item{},
			Instances: make([]string, 0),
			Type:      pb.ActionType_INSTANCE_RENEWAL,
			Created:   now,
			Account:   acc.GetUuid(),
			Currency:  acc.Currency,
			Meta: map[string]*structpb.Value{
				"creator":      structpb.NewStringValue("system"),
				"auto_created": structpb.NewBoolValue(true),
			},
			TaxOptions: &pb.TaxOptions{
				TaxRate: tax,
			},
		},
	}

	var (
		expirations = make([]int64, 0)
	)
	const monthSecs = 3600 * 24 * 30
	billingData := graph.BillingData{
		RenewalData: make(map[string]graph.RenewalData),
	}
	var (
		requireEmailApproved = false
		requirePhoneApproved = false
	)
	for _, d := range data {
		inst := d.Instance
		initCost, _ := s.instances.CalculateInstanceEstimatePrice(inst, false)
		_, summary, err := s.promocodes.GetDiscountPriceByInstance(inst, false, true)
		if err != nil {
			log.Error("Error calculating instance estimate price", zap.Error(err))
			continue
		}
		initCost *= rate

		expireDate := time.Unix(d.ExpireAt, 0)
		untilDate := computeBillingUntilDate(d.ExpireAt, d.Period, func() int64 {
			if inst.GetMeta() != nil {
				return inst.GetMeta().Started
			}
			return 0
		}())

		bp := inst.GetBillingPlan()
		product, hasProduct := bp.GetProducts()[inst.GetProduct()]
		if !hasProduct {
			log.Warn("Product not found in billing plan", zap.String("product", inst.GetProduct()))
		}
		invoicePrefixVal, _ := bp.GetMeta()["prefix"]
		invoicePrefix := invoicePrefixVal.GetStringValue() + " "
		productTitle := product.GetTitle() + " "

		renewDescription := formatInvoiceLineDescription(invoicePrefix, productTitle, inst, expireDate, untilDate)

		billingData.RenewalData[inst.GetUuid()] = graph.RenewalData{
			ExpirationTs: d.ExpireAt,
		}

		if bp.Properties != nil {
			if bp.Properties.PhoneVerificationRequired {
				requirePhoneApproved = true
			}
			if bp.Properties.EmailVerificationRequired {
				requireEmailApproved = true
			}
			if !bp.Properties.AutoRenew {
			}
		} else {
		}

		promoItems := make([]*pb.Item, 0)
		for _, sum := range summary {
			price := -sum.DiscountAmount * rate
			promoItems = append(promoItems, &pb.Item{
				Description: fmt.Sprintf("Скидка %s (промокод %s)", renewDescription, sum.Code),
				Amount:      1,
				Unit:        "Pcs",
				Price:       price,
				ApplyTax:    true,
			})
		}
		item := &pb.Item{
			Description: renewDescription,
			Amount:      1,
			Unit:        "Pcs",
			Price:       initCost,
			ApplyTax:    true,
		}
		inv.Items = append(inv.Items, item)
		inv.Items = append(inv.Items, promoItems...)
		inv.Instances = append(inv.Instances, d.Instance.GetUuid())
		expirations = append(expirations, d.ExpireAt)
	}
	inv.Properties = &pb.AdditionalProperties{
		PhoneVerificationRequired: requirePhoneApproved,
		EmailVerificationRequired: requireEmailApproved,
	}
	inv.SetBillingData(&billingData)

	if len(inv.Items) == 0 {
		return errNothingToRenew
	}

	slices.Sort(expirations)
	var dueDate = expirations[len(expirations)-1]
	if dueDate < now {
		dueDate = now + monthSecs
	}
	inv.Deadline = dueDate

	if asDraft {
		inv.Status = pb.BillingStatus_DRAFT
	}

	if inv.Total < 0 {
		log.Warn("Total less than 0, skipping invoice creation. Wtf?")
		return errNothingToRenew
	}

	accInvoices, err := s.invoices.List(ctx, acc.GetUuid())
	if err != nil {
		log.Error("Error listing invoices when looking for merge target", zap.Error(err))
		return fmt.Errorf("error listing invoices: %w", err)
	}
	if existing := findMergeableRenewalInvoice(filterInvoices(accInvoices), dueDate); existing != nil {
		if _, err = s.appendRenewalToExistingInvoice(ctx, log, existing, inv); err != nil {
			log.Error("Error merging renewal into existing invoice", zap.Error(err), zap.String("invoice", existing.GetUuid()))
			return fmt.Errorf("error merging renewal invoice: %w", err)
		}
	} else {
		resp, err := s.CreateInvoice(ctx, connect.NewRequest(&pb.CreateInvoiceRequest{
			IsSendEmail: true,
			Invoice:     inv.Invoice,
		}))
		if err != nil {
			log.Error("Error creating invoice", zap.Error(err))
			return fmt.Errorf("error creating invoice: %w", err)
		}
		log.Info("Created invoice", zap.String("uuid", resp.Msg.GetUuid()), zap.Int("item_count", len(inv.Items)))
	}

	// Reset all forced dates because invoice is created
	for _, d := range data {
		if d.Instance == nil {
			continue
		}
		zero := int64(0)
		if err = s.instances.SetForcedRenewInvoice(ctx, d.Instance, &zero); err != nil {
			log.Error("Error resetting forced renew invoice date", zap.String("instance", d.Instance.GetUuid()), zap.Error(err))
		}
	}

	delaySeconds(601)
	return nil
}

func nextRenewalBillDate(invoices []*graph.Invoice, instance string, expires, period, started, now int64, isExp func(now, expiringAt, period int64, forcedDate *int64) bool, forcedDate *int64) (int64, bool) {
	var latest int64
	for _, ts := range renewalExpirations(invoices, instance) {
		if ts > latest {
			latest = ts
		}
	}

	// Bill the live expiration, same as before. The one exception is a manual
	// renew that pushed that date one period past the month due now: charge
	// the skipped month, and nothing behind it. A wider hole means the service
	// is already paid further ahead, so it is not walked one month per run.
	bill := expires
	if next, ok := skippedRenewalPeriod(latest, expires, period, started); ok &&
		isExp(now, next, period, nil) && !isExp(now, expires, period, nil) {
		bill = next
	}
	if bill <= 0 || !isExp(now, bill, period, forcedDate) {
		return 0, false
	}
	for _, ts := range renewalExpirations(invoices, instance) {
		if ts == bill {
			return 0, false
		}
	}
	return bill, true
}

// skippedRenewalPeriod is the single period between the latest invoice and the
// live expiration. It is set only when the live date sits on the period right
// after it.
func skippedRenewalPeriod(latest, expires, period, started int64) (int64, bool) {
	if latest <= 0 || latest >= expires {
		return 0, false
	}
	next := advanceRenewalExpiration(latest, period, started)
	if next <= 0 || next >= expires {
		return 0, false
	}
	advanced := advanceRenewalExpiration(next, period, started)
	if advanced < expires && expires-advanced >= 24*60*60 {
		return 0, false
	}
	return next, true
}

func renewalExpirations(invoices []*graph.Invoice, instance string) []int64 {
	var out []int64
	for _, inv := range invoices {
		if inv == nil {
			continue
		}
		bData := inv.BillingData()
		if bData == nil || bData.RenewalData == nil {
			continue
		}
		if val, ok := bData.RenewalData[instance]; ok && val.ExpirationTs > 0 {
			out = append(out, val.ExpirationTs)
		}
	}
	return out
}

// serviceExpirationAhead reports that the provider expiration is already
// later than the period an invoice is charging for.
func serviceExpirationAhead(inst *ipb.Instance, billedExpiration int64) bool {
	if inst == nil || billedExpiration <= 0 {
		return false
	}
	return prepaidExpiration(inst) > billedExpiration
}

func prepaidExpiration(inst *ipb.Instance) int64 {
	data := inst.GetData()
	if data == nil {
		return 0
	}
	if v, ok := numberDataField(data, "expiration"); ok {
		return v
	}
	if v, ok := numberDataField(data, "last_monitoring"); ok {
		return v
	}
	return 0
}

func numberDataField(data map[string]*structpb.Value, key string) (int64, bool) {
	v, ok := data[key]
	if !ok || v == nil {
		return 0, false
	}
	n := v.GetNumberValue()
	if n <= 0 {
		return 0, false
	}
	return int64(n), true
}

func advanceRenewalExpiration(prev, period, started int64) int64 {
	if period == billingMonthSecs {
		anchor := started
		if anchor <= 0 {
			anchor = prev
		}
		return periods.GetNextDate(prev, periods.BillingMonth, anchor)
	}
	if period <= 0 {
		return prev
	}
	return prev + period
}

func filterInvoices(invoices []*graph.Invoice) []*graph.Invoice {
	var filteredInvoices []*graph.Invoice
	for _, inv := range invoices {
		if inv.GetStatus() == pb.BillingStatus_RETURNED || inv.GetStatus() == pb.BillingStatus_CANCELED || inv.GetStatus() == pb.BillingStatus_TERMINATED {
			continue
		}
		filteredInvoices = append(filteredInvoices, inv)
	}
	return filteredInvoices
}

func filterInstances(instances []*ipb.Instance) []*ipb.Instance {
	var filteredInstances []*ipb.Instance
	for _, inst := range instances {
		if inst.BillingPlan == nil {
			continue
		}
		if inst.GetStatus() == statuses.NoCloudStatus_DEL || inst.GetStatus() == statuses.NoCloudStatus_UNSPECIFIED {
			continue
		}
		if inst.GetState().GetState() == states.NoCloudState_DELETED || inst.GetState().GetState() == states.NoCloudState_PENDING ||
			inst.GetState().GetState() == states.NoCloudState_UNKNOWN || inst.GetState().GetState() == states.NoCloudState_INIT {
			continue
		}
		filteredInstances = append(filteredInstances, inst)
	}
	return filteredInstances
}

func findMergeableRenewalInvoice(invoices []*graph.Invoice, deadline int64) *graph.Invoice {
	var found *graph.Invoice
	for _, inv := range invoices {
		if inv == nil || inv.Invoice == nil {
			continue
		}
		if inv.GetType() != pb.ActionType_INSTANCE_RENEWAL {
			continue
		}
		if inv.GetStatus() != pb.BillingStatus_UNPAID && inv.GetStatus() != pb.BillingStatus_DRAFT {
			continue
		}
		if inv.Meta == nil || !inv.Meta["auto_created"].GetBoolValue() {
			continue
		}
		if inv.GetDeadline() != deadline {
			continue
		}
		if found == nil || inv.GetCreated() < found.GetCreated() {
			found = inv
		}
	}
	return found
}

func (s *BillingServiceServer) appendRenewalToExistingInvoice(ctx context.Context, log *zap.Logger, existing *graph.Invoice, add *graph.Invoice) (*graph.Invoice, error) {
	merged, skipped := prepareMergedRenewalInvoice(existing, add)
	if skipped {
		log.Info("Existing invoice already contains all instances, skip merge", zap.String("invoice", existing.GetUuid()))
		return existing, nil
	}

	resp, err := s.UpdateInvoice(ctxWithRoot(ctx), connect.NewRequest(&pb.UpdateInvoiceRequest{
		Invoice:     merged,
		IsSendEmail: true,
	}))
	if err != nil {
		return nil, err
	}
	existing.Invoice = resp.Msg
	log.Info("Merged renewal into existing invoice",
		zap.String("uuid", existing.GetUuid()),
		zap.Int("item_count", len(existing.GetItems())))
	return existing, nil
}

func prepareMergedRenewalInvoice(existing *graph.Invoice, add *graph.Invoice) (*pb.Invoice, bool) {
	newInstances := make([]string, 0)
	for _, id := range add.GetInstances() {
		if id != "" && !slices.Contains(existing.GetInstances(), id) {
			newInstances = append(newInstances, id)
		}
	}
	if len(newInstances) == 0 {
		return existing.Invoice, true
	}

	target := proto.Clone(existing.Invoice).(*pb.Invoice)
	target.Instances = append(target.GetInstances(), newInstances...)
	target.Items = append(target.GetItems(), add.GetItems()...)

	tgt := &graph.Invoice{Invoice: target}
	src := &graph.Invoice{Invoice: add.Invoice}
	tgtBD := tgt.BillingData()
	srcBD := src.BillingData()
	if tgtBD == nil {
		tgtBD = &graph.BillingData{RenewalData: map[string]graph.RenewalData{}}
	}
	if tgtBD.RenewalData == nil {
		tgtBD.RenewalData = map[string]graph.RenewalData{}
	}
	if srcBD != nil && srcBD.RenewalData != nil {
		for k, v := range srcBD.RenewalData {
			tgtBD.RenewalData[k] = v
		}
	}
	tgt.SetBillingData(tgtBD)
	return tgt.Invoice, false
}
