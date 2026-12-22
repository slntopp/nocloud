package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arangodb/go-driver"
	epb "github.com/slntopp/nocloud-proto/events"
	accpb "github.com/slntopp/nocloud-proto/registry/accounts"
	settingspb "github.com/slntopp/nocloud-proto/settings"
	"github.com/slntopp/nocloud/pkg/nocloud/payments"
	"github.com/slntopp/nocloud/pkg/nocloud/payments/whmcs_gateway"
	per "github.com/slntopp/nocloud/pkg/nocloud/periods"
	ps "github.com/slntopp/nocloud/pkg/pubsub"
	"github.com/slntopp/nocloud/pkg/pubsub/billing"
	"github.com/slntopp/nocloud/pkg/pubsub/services_registry"
	"github.com/wI2L/jsondiff"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/metadata"

	"connectrpc.com/connect"
	"github.com/slntopp/nocloud-proto/access"
	pb "github.com/slntopp/nocloud-proto/billing"
	driverpb "github.com/slntopp/nocloud-proto/drivers/instance/vanilla"
	elpb "github.com/slntopp/nocloud-proto/events_logging"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

var invoicesPaidMutex = &sync.Mutex{}

func firstInvoiceInstance(inv *graph.Invoice) string {
	if inv == nil {
		return ""
	}
	for _, id := range inv.GetInstances() {
		if id = strings.TrimSpace(id); id != "" {
			return id
		}
	}
	return ""
}

func metaForNoCloudInvoicePayment(inv *graph.Invoice) *applyTransactionMeta {
	if inv == nil {
		return nil
	}
	num := strings.TrimSpace(inv.GetNumber())
	if num == "" {
		num = inv.GetUuid()
	}
	return &applyTransactionMeta{
		TransactionType: "invoice payment",
		InvoiceUUID:     inv.GetUuid(),
		InvoiceNumber:   strings.TrimSpace(inv.GetNumber()),
		InstanceUUID:    firstInvoiceInstance(inv),
		Description:     fmt.Sprintf("Payment for invoice %s", num),
	}
}

func metaForTopUpInvoicePaid(inv *graph.Invoice) *applyTransactionMeta {
	if inv == nil {
		return nil
	}
	num := strings.TrimSpace(inv.GetNumber())
	if num == "" {
		num = inv.GetUuid()
	}
	return &applyTransactionMeta{
		TransactionType: "invoice top-up",
		InvoiceUUID:     inv.GetUuid(),
		InvoiceNumber:   strings.TrimSpace(inv.GetNumber()),
		InstanceUUID:    firstInvoiceInstance(inv),
		Description:     fmt.Sprintf("Top-up invoice %s", num),
	}
}

func metaForInvoiceRefund(inv *graph.Invoice) *applyTransactionMeta {
	if inv == nil {
		return &applyTransactionMeta{TransactionType: "correct", Description: "Invoice correction / reversal"}
	}
	num := strings.TrimSpace(inv.GetNumber())
	if num == "" {
		num = inv.GetUuid()
	}
	return &applyTransactionMeta{
		TransactionType: "correct",
		InvoiceUUID:     inv.GetUuid(),
		InvoiceNumber:   strings.TrimSpace(inv.GetNumber()),
		InstanceUUID:    firstInvoiceInstance(inv),
		Description:     fmt.Sprintf("Reversal (invoice %s)", num),
	}
}

type skipPayWithBalanceRedisLockCtxKey struct{}

func contextWithSkipPayWithBalanceRedisLock(parent context.Context) context.Context {
	return context.WithValue(parent, skipPayWithBalanceRedisLockCtxKey{}, struct{}{})
}

func skipPayWithBalanceRedisLock(ctx context.Context) bool {
	_, ok := ctx.Value(skipPayWithBalanceRedisLockCtxKey{}).(struct{})
	return ok
}

type pair[T any] struct {
	f T
	s T
}

func equalFloats(a, b float64) bool {
	const equalFloatsEpsilon = 0.0001
	return a == b || math.Abs(a-b) < equalFloatsEpsilon
}

func invoicesEqual(a, b *pb.Invoice, ignoreNulls bool) bool {
	if a == nil || b == nil {
		return false
	}
	_a := proto.Clone(a).(*pb.Invoice)
	_b := proto.Clone(b).(*pb.Invoice)
	if ignoreNulls {
		if _a.Items == nil {
			_b.Items = nil
		}
		if _a.Transactions == nil {
			_b.Transactions = nil
		}
		if _a.Instances == nil {
			_b.Instances = nil
		}
	}
	prepare := func(i *pb.Invoice) {
		if i.Items == nil {
			i.Items = []*pb.Item{}
		}
		if i.Transactions == nil {
			i.Transactions = []string{}
		}
		if i.Instances == nil {
			i.Instances = []string{}
		}
		if i.Meta == nil {
			i.Meta = make(map[string]*structpb.Value)
		}
		if i.TaxOptions == nil {
			i.TaxOptions = &pb.TaxOptions{}
		}
	}
	prepare(_a)
	prepare(_b)
	if len(_a.Items) != len(_b.Items) {
		return false
	}
	for i := range _a.Items {
		if _a.Items[i] == nil && _b.Items[i] != nil || _b.Items[i] == nil && _a.Items[i] != nil {
			return false
		}
		if _a.Items[i] == nil {
			continue
		}
		i1 := _a.Items[i]
		i2 := _b.Items[i]
		if i1.Amount != i2.Amount || i1.Description != i2.Description || i1.Unit != i2.Unit || i1.ApplyTax != i2.ApplyTax {
			return false
		}
		if !equalFloats(i1.Price, i2.Price) {
			return false
		}
	}
	if (_a.Currency == nil && _b.Currency != nil) ||
		(_a.Currency != nil && _b.Currency == nil) ||
		(_a.Currency != nil && _b.Currency != nil && _a.Currency.GetId() != _b.Currency.GetId()) {
		return false
	}
	if _a.TaxOptions.TaxRate != _b.TaxOptions.TaxRate {
		return false
	}
	_a.Currency = nil
	_b.Currency = nil
	_a.Items = nil
	_b.Items = nil
	_a.Total = 0 // It calculated based on items anyway
	_b.Total = 0
	patch, err := jsondiff.Compare(_a, _b)
	if err != nil {
		return false
	}
	return len(patch) == 0
}

var forbiddenStatusConversions = make([]pair[pb.BillingStatus], 0)

func checkAdditionalProperties(conf InvoicesConf, inv graph.Invoice, acc graph.Account) error {
	props := inv.GetProperties()
	if props != nil && props.GetEmailVerificationRequired() && !acc.GetIsEmailVerified() {
		return fmt.Errorf("email is not verified")
	}
	if (props != nil && props.GetPhoneVerificationRequired() && !acc.GetIsPhoneVerified()) ||
		(conf.ForceRequirePhoneVerification && !acc.GetIsPhoneVerified()) {
		return fmt.Errorf("phone is not verified")
	}
	return nil
}

const instanceOwner = `
LET account = LAST( // Find Instance owner Account
    FOR node, edge, path IN 4
    INBOUND DOCUMENT(@@instances, @instance)
    GRAPH @permissions
    FILTER path.edges[*].role == ["owner","owner","owner","owner"]
    FILTER IS_SAME_COLLECTION(node, @@accounts)
        RETURN node
    )
RETURN account`

const invoicesByPaymentDate = `
FOR invoice IN @@invoices
FILTER invoice.payment && invoice.payment > 0
FILTER invoice.payment >= @date_from
FILTER invoice.payment < @date_to
%s
RETURN invoice
`

const unpaidInvoicesByCreatedDate = `
FOR invoice IN @@invoices
FILTER invoice.payment == null || invoice.payment == 0
FILTER invoice.created >= @date_from
FILTER invoice.created < @date_to
%s
RETURN invoice
`

const invoicesByForcedNumber = `
FOR invoice IN @@invoices
FILTER invoice.payment && invoice.payment > 0
FILTER invoice.meta["%s"] == @search_number
FILTER TO_NUMBER(@now_unix) - TO_NUMBER(invoice.meta["%s"]) < 3600

LET account_raw = DOCUMENT(@@accounts, invoice.account)
LET account = account_raw == null ? {} : account_raw
FILTER @bound_group == "" || account.account_group == @bound_group
RETURN invoice
`

const forcedNumberMetaKey = "forced_invoice_number"
const forcedNumberDateMetaKey = "forced_invoice_number_date"

func (s *BillingServiceServer) GetNewNumber(log *zap.Logger, invoicesQuery string, date time.Time, template string, resetMode string, boundGroup string) (string, int, bool, error) {
	log = log.Named("GetNewNumber")

	if invoicesQuery == invoicesByPaymentDate {
		forcedNumber, err := s.obtainForcedInvoiceNumber(boundGroup)
		if err != nil {
			log.Error("Failed to obtain forced invoice number", zap.Error(err))
			return "", 0, false, fmt.Errorf("failed to obtain forced invoice number. %w", err)
		}
		if forcedNumber > 0 {
			log.Info("Using forced invoice number", zap.Int("number", forcedNumber))
			bindVars := map[string]interface{}{
				"@accounts":     schema.ACCOUNTS_COL,
				"@invoices":     schema.INVOICES_COL,
				"now_unix":      time.Now().Unix(),
				"search_number": forcedNumber,
				"bound_group":   boundGroup,
			}
			cur, err := s.db.Query(context.Background(), fmt.Sprintf(invoicesByForcedNumber, forcedNumberMetaKey, forcedNumberDateMetaKey), bindVars)
			if err != nil {
				log.Error("Failed to get invoices with forced number", zap.Error(err))
				return "", 0, false, fmt.Errorf("failed to get invoices. %w", err)
			}
			defer cur.Close()
			if cur.HasMore() {
				if err := s.saveForcedInvoiceNumber(boundGroup, 0); err != nil {
					log.Error("Failed to reset forced invoice number after use", zap.Error(err))
				}
				log.Info("Forced invoice number is already used by another invoice. Resetting forced number and searching for new one", zap.Int("number", forcedNumber))
				goto numberSearch
			}
			return s.invoices.ParseNumberIntoTemplate(template, forcedNumber, date), forcedNumber, true, nil
		}
	}

numberSearch:
	var dateFrom, dateTo int64
	switch resetMode {
	case "DAILY":
		dateFrom = time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location()).Unix()
		dateTo = time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, date.Location()).
			AddDate(0, 0, 1).Unix()
	case "MONTHLY":
		dateFrom = time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, date.Location()).Unix()
		dateTo = time.Date(date.Year(), date.Month(), 1, 0, 0, 0, 0, date.Location()).
			AddDate(0, 1, 0).Unix()
	case "YEARLY":
		dateFrom = time.Date(date.Year(), 1, 1, 0, 0, 0, 0, date.Location()).Unix()
		dateTo = time.Date(date.Year()+1, 1, 1, 0, 0, 0, 0, date.Location()).Unix()
	default:
		log.Info("Reset mode is unknown. Using max range", zap.String("mode", resetMode))
		dateFrom = 0
		dateTo = int64(^uint64(0) >> 1) // max int64
	}

	bindVars := map[string]interface{}{
		"@accounts":   schema.ACCOUNTS_COL,
		"@invoices":   schema.INVOICES_COL,
		"date_from":   dateFrom,
		"date_to":     dateTo,
		"bound_group": boundGroup,
	}

	invoicesQuery = fmt.Sprintf(invoicesQuery, `
LET account_raw = DOCUMENT(@@accounts, invoice.account)
LET account = account_raw == null ? {} : account_raw
FILTER @bound_group == "" || account.account_group == @bound_group
`)
	cur, err := s.db.Query(context.Background(), invoicesQuery, bindVars)
	if err != nil {
		log.Error("Failed to get invoices to define number", zap.Error(err))
		return "", 0, false, fmt.Errorf("failed to get invoices. %w", err)
	}
	defer cur.Close()
	number := 1
	for {
		result := map[string]interface{}{}
		invoice := &graph.Invoice{
			Invoice:           &pb.Invoice{},
			InvoiceNumberMeta: &graph.InvoiceNumberMeta{},
		}
		_, err := cur.ReadDocument(context.Background(), &result)
		if err != nil {
			if driver.IsNoMoreDocuments(err) {
				break
			}
			log.Error("Failed to get invoices", zap.Error(err))
			return "", 0, false, fmt.Errorf("failed to decode invoices. %w", err)
		}
		if err = s.invoices.DecodeInvoice(result, invoice); err != nil {
			return "", 0, false, fmt.Errorf("failed to decode invoice. %w", err)
		}
		if invoice.NumericNumber >= number {
			number = invoice.NumericNumber + 1
		}
	}

	return s.invoices.ParseNumberIntoTemplate(template, number, date), number, false, nil
}

func (s *BillingServiceServer) obtainForcedInvoiceNumber(accGroup string) (int, error) {
	if accGroup == "" {
		invConf := MakeInvoicesConf(s.log, &s.settingsClient)
		return invConf.StartWithNumber, nil
	}
	group, err := s.accounts.GetAccountClientGroup(context.Background(), accGroup)
	if err != nil {
		return 0, err
	}
	if group.HasOwnInvoiceOrder {
		return int(group.InvoiceOrderSettings.StartWithNumber), nil
	}
	invConf := MakeInvoicesConf(s.log, &s.settingsClient)
	return invConf.StartWithNumber, nil
}

func (s *BillingServiceServer) saveForcedInvoiceNumber(accGroup string, num int) error {
	saveInGlobalSettings := func(num int) error {
		invConf := MakeInvoicesConf(s.log, &s.settingsClient)
		invConf.StartWithNumber = num
		ctx := context.Background()
		ctx = context.WithValue(ctx, nocloud.NoCloudAccount, schema.ROOT_ACCOUNT_KEY)
		ctx = context.WithValue(ctx, nocloud.NoCloudRootAccess, 4)
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+s.rootToken)
		b, err := json.Marshal(invConf)
		if err != nil {
			return err
		}
		_, err = s.settingsClient.Put(ctx, &settingspb.PutRequest{
			Key:   invKey,
			Value: string(b),
		})
		if err != nil {
			return err
		}
		return nil
	}
	if accGroup == "" {
		return saveInGlobalSettings(num)
	}
	group, err := s.accounts.GetAccountClientGroup(context.Background(), accGroup)
	if err != nil {
		return err
	}
	if group.HasOwnInvoiceOrder {
		group.InvoiceOrderSettings.StartWithNumber = int64(num)
		if _, err = s.accGroups.Update(context.Background(), group); err != nil {
			return err
		}
		return nil
	}
	return saveInGlobalSettings(num)
}

func (s *BillingServiceServer) GetInvoices(ctx context.Context, r *connect.Request[pb.GetInvoicesRequest]) (*connect.Response[pb.Invoices], error) {
	log := s.log.Named("GetInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)

	req := r.Msg
	log.Debug("Request received", zap.String("requester", requester))

	acc := requester

	query := `FOR t IN @@invoices`
	vars := map[string]interface{}{
		"@invoices":   schema.INVOICES_COL,
		"@currencies": schema.CUR_COL,
	}

	if req.GetUuid() != "" {
		return s._HandleGetSingleInvoice(ctx, acc, req.GetUuid())
	}

	if req.Account != nil {
		acc = *req.Account
		node := driver.NewDocumentID(schema.ACCOUNTS_COL, acc)
		if !s.ca.HasAccess(ctx, requester, node, access.Level_ADMIN) && requester != req.GetAccount() {
			return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
		}
		query += ` FILTER t.account == @acc`
		vars["acc"] = acc
	} else {
		if !s.ca.HasAccess(ctx, requester, driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY), access.Level_ROOT) {
			query += ` FILTER t.account == @acc && t.status != @statusDraft && t.status != @statusTerm && t.status != @statusCancelled `
			vars["acc"] = acc
			vars["statusDraft"] = pb.BillingStatus_DRAFT
			vars["statusTerm"] = pb.BillingStatus_TERMINATED
			vars["statusCancelled"] = pb.BillingStatus_CANCELED
		}
	}

	if req.GetFilters() != nil {
		var accountGroupUuids []interface{}
		var noGroup bool

		for key, value := range req.GetFilters() {
			if key == "payment" || key == "total" || key == "processed" || key == "created" || key == "returned" || key == "deadline" {
				values := value.GetStructValue().AsMap()
				if val, ok := values["from"]; ok {
					from := val.(float64)
					query += fmt.Sprintf(` FILTER t["%s"] >= %f`, key, from)
				}

				if val, ok := values["to"]; ok {
					to := val.(float64)
					query += fmt.Sprintf(` FILTER t["%s"] <= %f`, key, to)
				}
			} else if key == "number" {
				query += fmt.Sprintf(` FILTER t["%s"] LIKE "%s"`, key, "%"+value.GetStringValue()+"%")
			} else if key == "whmcs_invoice_id" {
				query += fmt.Sprintf(` FILTER t.meta["%s"] LIKE "%s"`, key, "%"+value.GetStringValue()+"%")
			} else if key == "search_param" {
				query += fmt.Sprintf(`
LET acc = DOCUMENT(@@accounts, t.account)
FILTER LOWER(t["number"]) LIKE LOWER("%s") || t._key LIKE "%s" || t.meta["whmcs_invoice_id"] LIKE "%s" || LOWER(acc.title) LIKE LOWER("%s") || LOWER(acc.data.email) LIKE LOWER("%s")`,
					"%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%")
				vars["@accounts"] = schema.ACCOUNTS_COL
			} else if key == "currency" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER TO_NUMBER(t.currency.id) in @%s`, "currencyIds")
				vars["currencyIds"] = values
				log.Debug("Added currency filter", zap.Any("values", values), zap.String("query", query))
			} else if key == "instances" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER LENGTH(INTERSECTION(@%s, t.instances)) > 0`, "instancesUuids")
				vars["instancesUuids"] = values
			} else if key == "uuid" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += ` FILTER t._key in @invoiceUuids`
				vars["invoiceUuids"] = values
			} else if key == "no_group" {
				noGroup = value.GetBoolValue()
			} else if key == "account_groups" {
				accountGroupUuids = value.GetListValue().AsSlice()
			} else {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER t["%s"] in @%s`, key, key)
				vars[key] = values
			}
		}

		if noGroup || len(accountGroupUuids) > 0 {
			vars["@accounts"] = schema.ACCOUNTS_COL
			query += ` LET _acc_grp = DOCUMENT(@@accounts, t.account)`
			var conditions []string
			if len(accountGroupUuids) > 0 {
				vars["account_groups"] = accountGroupUuids
				conditions = append(conditions, `(_acc_grp.account_group in @account_groups) || (_acc_grp.accountGroup in @account_groups)`)
			}
			if noGroup {
				conditions = append(conditions, `(IS_NULL(_acc_grp.account_group) OR _acc_grp.account_group == "") AND (IS_NULL(_acc_grp.accountGroup) OR _acc_grp.accountGroup == "")`)
			}
			query += ` FILTER ` + strings.Join(conditions, ` || `)
		}
	}

	if req.Field != nil && req.Sort != nil {
		subQuery := ` SORT t.%s %s`
		field, sort := req.GetField(), req.GetSort()

		if field == "whmcs_invoice_id" {
			field = `meta["whmcs_invoice_id"]`
		}

		if field == "total" {
			if sort == "asc" {
				sort = "desc"
			} else {
				sort = "asc"
			}
		}

		query += fmt.Sprintf(subQuery, field, sort)
	}

	if req.Page != nil && req.Limit != nil {
		if req.GetLimit() != 0 {
			limit, page := req.GetLimit(), req.GetPage()
			offset := (page - 1) * limit

			query += ` LIMIT @offset, @count`
			vars["offset"] = offset
			vars["count"] = limit
		}
	}
	query += ` RETURN merge(t, {uuid: t._key, currency: DOCUMENT(@@currencies, TO_STRING(TO_NUMBER(t.currency.id)))})`

	cursor, err := s.db.Query(ctx, query, vars)
	if err != nil {
		log.Error("Failed to retrieve invoices", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to retrieve invoices")
	}
	defer cursor.Close()

	conf := MakeInvoicesConf(log, &s.settingsClient)
	requirePhoneVer := conf.ForceRequirePhoneVerification

	var invoices []*pb.Invoice
	for {
		invoice := &pb.Invoice{}
		meta, err := cursor.ReadDocument(ctx, invoice)
		if err != nil {
			if driver.IsNoMoreDocuments(err) {
				break
			}
			log.Error("Failed to retrieve invoices", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to retrieve invoices")
		}
		invoice.Uuid = meta.Key
		if invoice.Properties == nil {
			invoice.Properties = &pb.AdditionalProperties{}
		}
		if requirePhoneVer {
			invoice.Properties.PhoneVerificationRequired = true
		}
		invoices = append(invoices, invoice)
	}

	resp := connect.NewResponse(&pb.Invoices{Pool: invoices})
	return resp, nil
}

func (s *BillingServiceServer) CreateInvoice(ctx context.Context, req *connect.Request[pb.CreateInvoiceRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("CreateInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)

	invoicesPaidMutex.Lock() // Locking simultaneous access to number manipulation
	defer invoicesPaidMutex.Unlock()

	t := req.Msg.Invoice
	log.Debug("Request received", zap.Any("invoice", t), zap.String("requester", requester))
	invConf := MakeInvoicesConf(log, &s.settingsClient)
	defCurr := MakeCurrencyConf(log, &s.settingsClient).Currency

	includeTaxInPrices := invConf.TaxIncluded

	if t == nil {
		return nil, status.Error(codes.InvalidArgument, "Invoice is nil")
	}
	if t.GetStatus() == pb.BillingStatus_BILLING_STATUS_UNKNOWN {
		t.Status = pb.BillingStatus_DRAFT
	}
	if t.GetType() == pb.ActionType_ACTION_TYPE_UNKNOWN {
		t.Type = pb.ActionType_NO_ACTION
	}
	if t.TaxOptions == nil {
		t.TaxOptions = &pb.TaxOptions{}
	}
	t.TaxOptions.TaxIncluded = includeTaxInPrices

	rootNs := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	rootAccess := s.ca.HasAccess(ctx, requester, rootNs, access.Level_ROOT)
	if !rootAccess && t.Account != requester && !hasInternalAccess(ctx) {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}

	if t.Account == "" {
		return nil, status.Error(codes.InvalidArgument, "Missing account")
	}
	if t.Currency == nil {
		t.Currency = defCurr
	}
	if t.Transactions == nil {
		t.Transactions = []string{}
	}
	if t.Instances == nil {
		t.Instances = []string{}
	}
	for _, i := range t.GetInstances() {
		if exists, err := s.instances.Exists(ctx, i); err != nil || !exists {
			log.Error("Given linked instance dont exists", zap.String("instance", i), zap.Error(err))
			return nil, status.Error(codes.InvalidArgument, "Instance you want to link do not exist")
		}
	}

	acc, err := s.accounts.GetAccountOrOwnerAccountIfPresent(ctx, t.Account)
	if err != nil {
		log.Error("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account")
	}
	tax := acc.GetTaxRate()
	t.TaxOptions.TaxRate = tax

	// Rounding invoice items
	cur, err := s.currencies.Get(ctx, t.Currency.GetId())
	if err != nil {
		log.Error("Failed to get currency", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get currency")
	}
	var newTotal, newSubtotal float64
	for _, item := range t.GetItems() {
		price := graph.Round(item.GetPrice(), cur.Precision, cur.Rounding)
		item.Price = price
		if item.GetApplyTax() {
			if includeTaxInPrices {
				priceRaw := price / (1 + t.GetTaxOptions().GetTaxRate())
				newTotal += price * float64(item.GetAmount())
				newSubtotal += priceRaw * float64(item.GetAmount())
			} else {
				priceTaxed := price + price*t.GetTaxOptions().GetTaxRate()
				newTotal += priceTaxed * float64(item.GetAmount())
				newSubtotal += price * float64(item.GetAmount())
			}
		} else {
			newTotal += price * float64(item.GetAmount())
			newSubtotal += price * float64(item.GetAmount())
		}
	}
	t.Total = graph.Round(newTotal, cur.Precision, cur.Rounding)
	t.Subtotal = graph.Round(newSubtotal, cur.Precision, cur.Rounding)

	now := time.Now()

	accGroup, err := s.accounts.GetAccountClientGroupAlwaysFound(ctx, acc.GetUuid())
	if err != nil {
		log.Error("Failed to get account group", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account group")
	}
	var (
		boundGroup  string
		template    = invConf.Template
		newTemplate = invConf.NewTemplate
		resetMode   = invConf.ResetCounterMode
	)
	if accGroup.HasOwnInvoiceOrder {
		boundGroup = accGroup.GetUuid()
		template = accGroup.InvoiceOrderSettings.Template
		newTemplate = accGroup.InvoiceOrderSettings.NewTemplate
		resetMode = accGroup.InvoiceOrderSettings.ResetCounterMode
	}
	var (
		strNum    string
		num       int
		wasForced bool
	)
	if t.Status == pb.BillingStatus_PAID {
		strNum, num, wasForced, err = s.GetNewNumber(log, invoicesByPaymentDate, now, template, resetMode, boundGroup)
		if err != nil {
			log.Error("Failed to get next paid number", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to get next number")
		}
	} else {
		strNum, num, wasForced, err = s.GetNewNumber(log, unpaidInvoicesByCreatedDate, now, newTemplate, "NONE", boundGroup)
		if err != nil {
			log.Error("Failed to get new number for invoice", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to get new number for invoice. "+err.Error())
		}
	}

	var pgKey string
	gws, err := s.pgs.List(ctx, true)
	if err != nil {
		log.Error("Failed to list payment gateways", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to list payment gateways. "+err.Error())
	}
	if t.PaymentGateway != "" {
		// Find existing
		var found bool
		for _, gw := range gws {
			if gw.GetKey() == t.PaymentGateway && gw.GetEnabled() {
				found = true
				break
			}
		}
		if !found {
			return nil, status.Error(codes.Internal, "Provided payment gateways not found or disabled")
		}
	} else {
		if len(gws) > 0 {
			pgKey = gws[0].GetKey()
		} else {
			log.Warn("Zero active payment gateways")
		}
	}

	if t.Meta == nil {
		t.Meta = make(map[string]*structpb.Value)
	}
	if t.Meta["creator"] == nil {
		t.Meta["creator"] = structpb.NewStringValue(requester)
	}
	if acc.GetPaymentsGateway() == "whmcs" || acc.GetPaymentsGateway() == "" {
		t.Meta["whmcs_sync_required"] = structpb.NewBoolValue(true)
	}
	if wasForced {
		t.Meta[forcedNumberMetaKey] = structpb.NewNumberValue(float64(num))
		t.Meta[forcedNumberDateMetaKey] = structpb.NewNumberValue(float64(time.Now().Unix()))
	}

	t.Number = strNum
	if t.Created == 0 {
		t.Created = now.Unix()
	}
	t.Processed = 0
	t.Returned = 0
	t.PaymentGateway = pgKey

	chosenCurrency, err := s.currencies.Get(ctx, t.Currency.GetId())
	if err != nil {
		log.Error("Failed to get currency", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get currency")
	}
	t.Currency = graph.CurrencyToPb(chosenCurrency)

	if s.useCustomKsefValidation {
		resp, _, err := s.ksefCustomClient.ValidateInvoice(ctx, s.rootToken, t)
		if err != nil {
			log.Error("Failed to validate invoice with custom KSeF client", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to validate invoice with KSeF client. "+err.Error())
		}
		if !resp.Valid || (resp.Errors != nil && len(resp.Errors) > 0) {
			log.Error("Invoice did not pass validation with custom KSeF client", zap.Any("validation_response", resp))
			return nil, status.Error(codes.InvalidArgument, "Invoice did not pass validation with KSeF client.")
		}
		s.log.Info("Invoice passed validation with custom KSeF client", zap.Any("validation_response", resp))
	}
	r, err := s.invoices.Create(ctx, &graph.Invoice{
		Invoice: t,
		InvoiceNumberMeta: &graph.InvoiceNumberMeta{
			NumericNumber:  num,
			NumberTemplate: invConf.NewTemplate,
		},
	})
	if err != nil {
		log.Error("Failed to create invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to create invoice")
	}

	if wasForced {
		if err = s.saveForcedInvoiceNumber(boundGroup, 0); err != nil {
			log.Error("Failed to reset forced invoice number", zap.Error(err))
		}
	}

	if err = s.invoicesPublisher(&epb.Event{
		Uuid: r.GetUuid(),
		Key:  billing.InvoiceCreated,
		Data: map[string]*structpb.Value{
			"gw-callback": structpb.NewBoolValue(payments.GetGatewayCallbackValue(ctx, req.Header())),
		},
	}); err != nil {
		log.Error("Failed to publish invoice creation", zap.Error(err))
	}

	nocloud.Log(log, &elpb.Event{
		Uuid:      r.GetUuid(),
		Entity:    "Invoices",
		Action:    "create",
		Scope:     "database",
		Rc:        0,
		Ts:        time.Now().Unix(),
		Snapshot:  &elpb.Snapshot{},
		Requestor: requester,
	})

	if acc.PaymentsGateway == "nocloud" {
		if t.Status == pb.BillingStatus_UNPAID {
			_ = s.SendEmailEvent("invoice_published", t.Account, formatInvoiceData(r.Invoice, accGroup, invConf))
		}
	}

	if t.Total <= 0 {
		go func() {
			if _, err = s.UpdateInvoiceStatus(ctx, connect.NewRequest(&pb.UpdateInvoiceStatusRequest{
				Uuid:   r.GetUuid(),
				Status: pb.BillingStatus_PAID,
			})); err != nil {
				log.Error("Failed to auto-pay 0 or less total invoice", zap.Error(err))
			}
		}()
	}

	resp := connect.NewResponse(r.Invoice)
	return resp, nil
}

func (s *BillingServiceServer) UpdateInvoiceStatus(ctx context.Context, req *connect.Request[pb.UpdateInvoiceStatusRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("UpdateInvoiceStatus")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	t := req.Msg
	log.Debug("UpdateInvoiceStatus request received")

	if t.GetStatus() == pb.BillingStatus_BILLING_STATUS_UNKNOWN {
		t.Status = pb.BillingStatus_DRAFT
	}

	ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	ok := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}

	old, err := s.invoices.Get(ctx, t.GetUuid())
	if err != nil {
		log.Error("Failed to get invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get invoice")
	}

	newStatus := t.GetStatus()
	oldStatus := old.GetStatus()

	if oldStatus == newStatus {
		return nil, status.Error(codes.InvalidArgument, "Same status")
	}
	if slices.Contains(forbiddenStatusConversions, pair[pb.BillingStatus]{oldStatus, newStatus}) {
		return nil, status.Error(codes.InvalidArgument, "Cannot convert from "+oldStatus.String()+" to "+newStatus.String())
	}

	if newStatus == pb.BillingStatus_PAID && old.GetAccount() != "" && !skipPayWithBalanceRedisLock(ctx) {
		var resp *connect.Response[pb.Invoice]
		err := s.withPayWithBalanceLockExec(ctx, old.GetAccount(), log, func(lockCtx context.Context) error {
			var innerErr error
			resp, innerErr = s.updateInvoiceStatusUnderMutex(lockCtx, log, requester, req)
			return innerErr
		})
		return resp, err
	}

	return s.updateInvoiceStatusUnderMutex(ctx, log, requester, req)
}

func (s *BillingServiceServer) updateInvoiceStatusUnderMutex(ctx context.Context, log *zap.Logger, requester string, req *connect.Request[pb.UpdateInvoiceStatusRequest]) (*connect.Response[pb.Invoice], error) {
	t := req.Msg

	invoicesPaidMutex.Lock() // Locking simultaneous access to number manipulation
	defer invoicesPaidMutex.Unlock()

	invConf := MakeInvoicesConf(log, &s.settingsClient)
	var (
		acc        = graph.Account{Account: &accpb.Account{}}
		accGroup   = &accpb.AccountGroup{}
		boundGroup string
		template   = invConf.Template
		_          = invConf.NewTemplate
		resetMode  = invConf.ResetCounterMode
	)

	old, err := s.invoices.Get(ctx, t.GetUuid())
	if err != nil {
		log.Error("Failed to get invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get invoice")
	}
	newInv := &graph.Invoice{
		Invoice:           proto.Clone(old.Invoice).(*pb.Invoice),
		DocumentMeta:      driver.DocumentMeta{Key: old.GetUuid()},
		InvoiceNumberMeta: &graph.InvoiceNumberMeta{},
	}

	newStatus := t.GetStatus()
	oldStatus := old.GetStatus()

	if oldStatus == newStatus {
		return nil, status.Error(codes.InvalidArgument, "Same status")
	}
	if slices.Contains(forbiddenStatusConversions, pair[pb.BillingStatus]{oldStatus, newStatus}) {
		return nil, status.Error(codes.InvalidArgument, "Cannot convert from "+oldStatus.String()+" to "+newStatus.String())
	}

	nowBeforeActions := time.Now().Unix()
	if newStatus == pb.BillingStatus_PAID && s.syncCreatedDate {
		newInv.Created = nowBeforeActions
	}
	newInv.Status = newStatus

	var strNum string
	var num int
	var wasForced bool
	var paidFromBalanceCtx bool
	var skipFiscalInvoiceNumber bool

	if newStatus == pb.BillingStatus_PAID {
		goto payment
	} else if newStatus == pb.BillingStatus_RETURNED {
		newInv.Returned = nowBeforeActions
		goto quit
	} else {
		goto quit
	}

payment:
	if req.Msg.GetParams().GetPaymentDate() != 0 {
		newInv.Payment = req.Msg.GetParams().GetPaymentDate()
	} else {
		newInv.Payment = nowBeforeActions
	}

	acc, err = s.accounts.GetAccountOrOwnerAccountIfPresent(ctx, old.Account)
	if err != nil {
		log.Error("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account")
	}
	accGroup, err = s.accounts.GetAccountClientGroupAlwaysFound(ctx, acc.GetUuid())
	if err != nil {
		log.Error("Failed to get account group", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account group")
	}
	if accGroup.HasOwnInvoiceOrder {
		boundGroup = accGroup.GetUuid()
		template = accGroup.InvoiceOrderSettings.Template
		_ = accGroup.InvoiceOrderSettings.NewTemplate
		resetMode = accGroup.InvoiceOrderSettings.ResetCounterMode
	}
	paidFromBalanceCtx, _ = ctx.Value("paid-with-balance").(bool)
	skipFiscalInvoiceNumber = paidFromBalanceCtx
	if !skipFiscalInvoiceNumber {
		strNum, num, wasForced, err = s.GetNewNumber(log, invoicesByPaymentDate, time.Unix(newInv.Payment, 0).In(time.Local), template, resetMode, boundGroup)
		if err != nil {
			log.Error("Failed to get next number", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to get next number")
		}
		newInv.Number = strNum
		newInv.NumericNumber = num
		newInv.NumberTemplate = invConf.Template
	}

quit:
	paidWithBalance, _ := ctx.Value("paid-with-balance").(bool)

	_newInv := proto.Clone(newInv.Invoice).(*pb.Invoice)
	if newInv.Meta == nil {
		newInv.Meta = map[string]*structpb.Value{}
	}
	if wasForced {
		newInv.Meta[forcedNumberMetaKey] = structpb.NewNumberValue(float64(num))
		newInv.Meta[forcedNumberDateMetaKey] = structpb.NewNumberValue(float64(time.Now().Unix()))
	}
	newInv.Meta["paid_with_balance"] = structpb.NewBoolValue(paidWithBalance)
	newInv.Transactions = nil
	newInv.Instances = nil
	newInv.Items = nil
	newInv, err = s.invoices.Update(ctx, newInv)
	if err != nil {
		log.Error("Failed to update invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to update invoice")
	}

	if wasForced {
		if err = s.saveForcedInvoiceNumber(boundGroup, 0); err != nil {
			log.Error("Failed to reset forced invoice number", zap.Error(err))
		}
	}

	if err = s.invoicesPublisher(&epb.Event{
		Uuid: old.GetUuid(),
		Key:  billing.InvoiceStatusToKey(newStatus),
		Data: map[string]*structpb.Value{
			"paid-with-balance": structpb.NewBoolValue(paidWithBalance),
			"gw-callback":       structpb.NewBoolValue(payments.GetGatewayCallbackValue(ctx, req.Header())),
			"old_status":        structpb.NewNumberValue(float64(oldStatus)),
		},
	}); err != nil {
		log.Error("Failed to publish invoice status update", zap.Error(err))
	}

	diff, _ := jsondiff.Compare(_newInv, old.Invoice)
	nocloud.Log(log, &elpb.Event{
		Uuid:      old.GetUuid(),
		Entity:    "Invoices",
		Action:    strings.ToLower(newStatus.String()),
		Scope:     "database",
		Rc:        0,
		Ts:        time.Now().Unix(),
		Snapshot:  &elpb.Snapshot{Diff: diff.String()},
		Requestor: requester,
	})

	if acc.PaymentsGateway == "nocloud" {
		if newStatus == pb.BillingStatus_PAID {
			inv, err := s.invoices.Get(ctx, newInv.GetUuid())
			if err == nil {
				_ = s.SendEmailEvent("invoice_paid", old.Account, formatInvoiceData(inv.Invoice, accGroup, invConf))
			} else {
				log.Error("Failed to get invoice for email event", zap.Error(err))
			}
		}
	}

	log.Info("Finished invoice update status")
	return connect.NewResponse(_newInv), nil
}

func formatInvoiceData(inv *pb.Invoice, accGroup *accpb.AccountGroup, invConf InvoicesConf) map[string]*structpb.Value {
	var companyDomain string
	var companyName string
	if accGroup == nil || !accGroup.HasOwnInvoiceBase ||
		accGroup.InvoiceParametersCustom == nil ||
		accGroup.InvoiceParametersCustom.InvoiceFromFields == nil {
		companyDomain = invConf.InvoiceFrom.CompanyDomain
		companyName = invConf.InvoiceFrom.CompanyName
	} else {
		companyDomain = accGroup.InvoiceParametersCustom.InvoiceFromFields.CompanyDomain
		companyName = accGroup.InvoiceParametersCustom.InvoiceFromFields.CompanyName
	}
	data := make(map[string]*structpb.Value)
	data["invoice_date_created"] = structpb.NewStringValue(time.Unix(inv.GetCreated(), 0).Format(time.DateOnly))
	data["invoice_num"] = structpb.NewStringValue(inv.GetNumber())
	data["invoice_amount_paid"] = structpb.NewStringValue(fmt.Sprintf("%.2f", inv.GetTotal()) + " " + inv.GetCurrency().GetCode())
	data["invoice_total"] = structpb.NewStringValue(fmt.Sprintf("%.2f", inv.GetTotal()) + " " + inv.GetCurrency().GetCode())
	data["invoice_date_due"] = structpb.NewStringValue(time.Unix(inv.GetDeadline(), 0).Format(time.DateOnly))
	data["company_domain"] = structpb.NewStringValue(companyDomain)
	data["company_name"] = structpb.NewStringValue(companyName)
	data["invoice_html_contents"] = structpb.NewStringValue(InvoiceItemsHTML(inv))
	return data
}

func formatTaxRate(taxRate float64, applyTax bool) string {
	if taxRate == 0 || !applyTax {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", taxRate*100)
}

func InvoiceItemsHTML(inv *pb.Invoice) string {
	if inv == nil {
		return ""
	}
	var b strings.Builder

	currencyCode := ""
	if inv.Currency != nil {
		currencyCode = inv.Currency.Code
	}

	b.WriteString(`<div class="invoice-items">` + "\n")

	b.WriteString(`<table>` + "\n")
	b.WriteString(`<thead>` + "\n")
	b.WriteString(`<tr>`)
	b.WriteString(`<th>#</th>`)
	b.WriteString(`<th>Description</th>`)
	b.WriteString(`<th>Quantity</th>`)
	b.WriteString(`<th>Unit</th>`)
	b.WriteString(`<th>Price</th>`)
	b.WriteString(`<th>VAT</th>`)
	b.WriteString(`<th>Total</th>`)
	b.WriteString(`</tr>` + "\n")
	b.WriteString(`</thead>` + "\n")

	b.WriteString(`<tbody>` + "\n")

	var subtotal float64
	var taxRate float64
	if inv.TaxOptions != nil {
		taxRate = inv.TaxOptions.TaxRate
	}
	if len(inv.Items) == 0 {
		b.WriteString(`<tr><td colspan="6">No items</td></tr>` + "\n")
	} else {
		for i, it := range inv.Items {
			if it == nil {
				continue
			}

			lineSubtotal := float64(it.Amount) * it.Price
			lineTotal := lineSubtotal
			if it.ApplyTax {
				if inv.TaxOptions != nil && !inv.TaxOptions.TaxIncluded {
					lineTotal += lineSubtotal * taxRate
				} else if inv.TaxOptions != nil && inv.TaxOptions.TaxIncluded {
					lineSubtotal = lineTotal / (1 + taxRate)
				}
			}
			subtotal += lineSubtotal

			b.WriteString(`<tr>`)
			b.WriteString(fmt.Sprintf(`<td>%d</td>`, i+1))
			b.WriteString(`<td>` + html.EscapeString(it.Description) + `</td>`)
			b.WriteString(fmt.Sprintf(`<td>%d</td>`, it.Amount))
			b.WriteString(`<td>` + html.EscapeString(it.Unit) + `</td>`)
			b.WriteString(`<td>` + formatAmount(lineSubtotal, currencyCode) + `</td>`)
			b.WriteString(`<td>` + formatTaxRate(taxRate, it.ApplyTax) + `</td>`)
			b.WriteString(`<td>` + formatAmount(lineTotal, currencyCode) + `</td>`)
			b.WriteString(`</tr>` + "\n")
		}
	}

	b.WriteString(`</tbody>` + "\n")

	b.WriteString(`<tfoot>` + "\n")

	b.WriteString(`<tr>`)
	b.WriteString(`<td colspan="5">Subtotal</td>`)
	if inv.Subtotal != 0 {
		b.WriteString(`<td>` + formatAmount(inv.Subtotal, currencyCode) + `</td>`)
	} else {
		b.WriteString(`<td>` + formatAmount(subtotal, currencyCode) + `</td>`)
	}
	b.WriteString(`</tr>` + "\n")

	b.WriteString(`<tr>`)
	b.WriteString(`<td colspan="5">VAT</td>`)
	b.WriteString(`<td>` + formatTaxRate(taxRate, true) + `</td>`)
	b.WriteString(`</tr>` + "\n")

	if inv.Total != 0 {
		b.WriteString(`<tr>`)
		b.WriteString(`<td colspan="5"><strong>Total</strong></td>`)
		b.WriteString(`<td><strong>` + formatAmount(inv.Total, currencyCode) + `</strong></td>`)
		b.WriteString(`</tr>` + "\n")
	}

	b.WriteString(`</tfoot>` + "\n")
	b.WriteString(`</table>` + "\n")
	b.WriteString(`</div>` + "\n")

	return b.String()
}

func formatAmount(v float64, currencyCode string) string {
	if currencyCode != "" {
		return fmt.Sprintf("%.2f %s", v, currencyCode)
	}
	return fmt.Sprintf("%.2f", v)
}

func (s *BillingServiceServer) validateNocloudPayWithBalance(ctx context.Context, inv *graph.Invoice, requester string) error {
	ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	ok := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT)
	if !ok && inv.GetAccount() != requester {
		return status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}
	if slices.Contains([]pb.BillingStatus{pb.BillingStatus_CANCELED, pb.BillingStatus_TERMINATED,
		pb.BillingStatus_BILLING_STATUS_UNKNOWN, pb.BillingStatus_DRAFT}, inv.GetStatus()) {
		return status.Error(codes.InvalidArgument, "Can't pay this invoice. Try again later or contact support")
	}
	if inv.GetStatus() == pb.BillingStatus_PAID {
		return status.Error(codes.InvalidArgument, "Invoice is already paid")
	}
	if inv.GetType() == pb.ActionType_BALANCE {
		return status.Error(codes.InvalidArgument, "Can't pay top-up balance invoice with balance")
	}
	return nil
}

func (s *BillingServiceServer) executeNocloudPayWithBalance(ctx context.Context, inv *graph.Invoice, log *zap.Logger) (*connect.Response[pb.PayWithBalanceResponse], error) {
	acc, err := s.accounts.Get(ctx, inv.GetAccount())
	if err != nil {
		log.Warn("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Account not found")
	}
	currConf := MakeCurrencyConf(log, &s.settingsClient)
	invConf := MakeInvoicesConf(log, &s.settingsClient)

	balance := acc.GetBalance()
	accCurrency := acc.Currency
	if accCurrency == nil {
		accCurrency = currConf.Currency
	}
	invCurrency := inv.Currency
	if invCurrency == nil {
		invCurrency = currConf.Currency
	}

	if accCurrency != invCurrency {
		balance, err = s.currencies.Convert(ctx, accCurrency, invCurrency, balance)
		if err != nil {
			log.Error("Failed to convert balance", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to convert balance")
		}
	}

	debitNet := graph.Round(inv.GetSubtotal(), invCurrency.Precision, invCurrency.Rounding)
	rounded := graph.Round(balance, invCurrency.Precision, invCurrency.Rounding)
	if rounded < debitNet {
		return nil, notEnoughBalance()
	}

	if err = checkAdditionalProperties(invConf, *inv, acc); err != nil {
		return nil, status.Error(codes.FailedPrecondition, "Failed to pay invoice. Error: "+err.Error())
	}

	ctx = contextWithSkipPayWithBalanceRedisLock(context.WithValue(ctx, "paid-with-balance", true))
	resp, err := s.UpdateInvoiceStatus(ctxWithRoot(ctx), connect.NewRequest(&pb.UpdateInvoiceStatusRequest{
		Uuid:   inv.GetUuid(),
		Status: pb.BillingStatus_PAID,
		Params: &pb.UpdateInvoiceStatusRequest_Params{
			IsSendEmail: true,
		},
	}))
	if err != nil {
		log.Error("Failed to update invoice status", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to paid with balance. Error: "+err.Error())
	}

	acc, err = s.accounts.Get(ctx, inv.GetAccount())
	if err != nil {
		log.Error("Failed to re-read account after invoice status update", zap.Error(err))
		return nil, status.Error(codes.Internal, "Account not found")
	}
	balance = acc.GetBalance()
	accCurrency = acc.Currency
	if accCurrency == nil {
		accCurrency = currConf.Currency
	}
	if accCurrency != invCurrency {
		balance, err = s.currencies.Convert(ctx, accCurrency, invCurrency, balance)
		if err != nil {
			log.Error("Failed to convert balance after invoice status update", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to convert balance")
		}
	}
	rounded = graph.Round(balance, invCurrency.Precision, invCurrency.Rounding)
	if rounded < debitNet {
		log.Error("Insufficient balance after marking invoice paid (concurrent spend?)",
			zap.String("invoice", inv.GetUuid()),
			zap.Float64("balance_rounded", rounded),
			zap.Float64("invoice_subtotal", inv.GetSubtotal()))
		return nil, notEnoughBalance()
	}

	log.Debug("Generating transaction after invoice payment")
	noCancelCtx, runSuspendChecks := s.withDeferredSuspendChecks(context.WithoutCancel(ctx), log)
	trCtx, err := graph.BeginTransaction(noCancelCtx, s.db, driver.TransactionCollections{
		Exclusive: []string{schema.TRANSACTIONS_COL, schema.RECORDS_COL, schema.ACCOUNTS_COL, schema.INVOICES_COL},
	})
	if err != nil {
		log.Error("Failed to start transaction", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to start transaction. Error: "+err.Error())
	}
	abort := func() {
		if err := graph.AbortTransaction(trCtx, s.db); err != nil {
			log.Error("Failed to abort transaction")
		}
	}
	commit := func() error {
		if err := graph.CommitTransaction(trCtx, s.db); err != nil {
			log.Error("Failed to commit transaction")
			return err
		}
		runSuspendChecks()
		return nil
	}

	tr, err := s.applyTransaction(ctxWithInternalAccess(trCtx), math.Min(balance, debitNet), inv.GetAccount(), invCurrency, true, metaForNoCloudInvoicePayment(inv))

	if err != nil {
		abort()
		log.Error("Failed to create transaction. INVOICE WAS PAID, ACTIONS WERE APPLIED, BUT USER HAVEN'T LOSE BALANCE", zap.Error(err))
		return nil, status.Error(codes.Internal, "Invoice was paid but still encountered an error. Error: "+err.Error())
	}
	if err = commit(); err != nil {
		log.Error("Failed to create transaction. INVOICE WAS PAID, ACTIONS WERE APPLIED, BUT USER HAVEN'T LOSE BALANCE", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to commit transaction. Error: "+err.Error())
	}
	if tr != nil {
		respTrans := resp.Msg.Transactions
		if respTrans == nil {
			respTrans = make([]string, 0)
		}
		respTrans = append(respTrans, tr.GetUuid())
		if err = s.invoices.Patch(noCancelCtx, resp.Msg.GetUuid(), map[string]interface{}{
			"transactions": respTrans,
		}); err != nil {
			log.Error("Failed to patch invoice", zap.Error(err))
			return nil, status.Error(codes.Internal, "Invoice was paid but still encountered an error. Error: "+err.Error())
		}
	}

	return connect.NewResponse(&pb.PayWithBalanceResponse{Success: true}), nil
}

// notEnoughBalance is the message the cabinet shows when PayWithBalance is refused.
// A grpc status.Error is forwarded by Connect as code "unknown" and the text
// "rpc error: code = FailedPrecondition desc = ...".
func notEnoughBalance() error {
	return connect.NewError(connect.CodeFailedPrecondition, errors.New("You do not have enough funds on your balance"))
}

func (s *BillingServiceServer) PayWithBalance(ctx context.Context, r *connect.Request[pb.PayWithBalanceRequest]) (*connect.Response[pb.PayWithBalanceResponse], error) {
	log := s.log.Named("PayWithBalance")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := r.Msg
	log.Debug("Request received", zap.Any("request", req), zap.String("requester", requester))

	if req.WhmcsId != 0 {
		lockAccount := requester
		if ncInv, err := s.whmcsGateway.GetInvoiceByWhmcsId(int(req.WhmcsId)); err == nil {
			if invNc, errGet := s.invoices.Get(ctx, ncInv.GetUuid()); errGet == nil {
				lockAccount = invNc.GetAccount()
			}
		}
		return s.withPayWithBalanceLock(ctx, lockAccount, log, func(ctx context.Context) (*connect.Response[pb.PayWithBalanceResponse], error) {
			return s.payWithBalanceWhmcsInvoice(ctx, req.WhmcsId)
		})
	}

	invPeek, err := s.invoices.Get(ctx, req.GetInvoiceUuid())
	if err != nil {
		log.Warn("Failed to get invoice", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Invoice not found")
	}

	return s.withPayWithBalanceLock(ctx, invPeek.GetAccount(), log, func(ctx context.Context) (*connect.Response[pb.PayWithBalanceResponse], error) {
		inv, err := s.invoices.Get(ctx, req.GetInvoiceUuid())
		if err != nil {
			log.Warn("Failed to get invoice", zap.Error(err))
			return nil, status.Error(codes.NotFound, "Invoice not found")
		}
		if errVal := s.validateNocloudPayWithBalance(ctx, inv, requester); errVal != nil {
			return nil, errVal
		}
		return s.executeNocloudPayWithBalance(ctx, inv, log)
	})
}

func (s *BillingServiceServer) payWithBalanceWhmcsInvoice(ctx context.Context, invId int64) (*connect.Response[pb.PayWithBalanceResponse], error) {
	log := s.log.Named("payWithBalanceWhmcsInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)

	log.Info("Paying WHMCS invoice with balance", zap.Int64("id", invId))
	inv, err := s.whmcsGateway.GetInvoice(ctx, int(invId))
	if err != nil {
		log.Warn("Failed to get invoice", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Invoice not found")
	}

	if slices.Contains([]string{"cancelled", "draft", "paid", "terminated"}, strings.ToLower(inv.Status)) {
		return nil, status.Error(codes.InvalidArgument, "Can't pay this invoice. Try again later or contact support")
	}

	const maxRetries = 5
	const retryInterval = 500 * time.Millisecond

	var ncInv *pb.Invoice
	var lookupErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		ncInv, lookupErr = s.whmcsGateway.GetInvoiceByWhmcsId(int(invId))
		if lookupErr == nil {
			break
		}
		if !errors.Is(whmcs_gateway.ErrNotFound, lookupErr) {
			log.Error("Failed to ensure that whmcs invoice exists in NoCloud", zap.Error(lookupErr))
			return nil, status.Error(codes.Internal, "Internal error. Couldn't find your invoice")
		}
		if attempt < maxRetries {
			log.Debug("NoCloud invoice not yet linked to WHMCS invoice, retrying",
				zap.Int64("whmcs_id", invId), zap.Int("attempt", attempt+1))
			time.Sleep(retryInterval)
		}
	}

	if ncInv != nil {
		log.Info("Found NoCloud invoice with this whmcs_id. Redirecting to pay it on NoCloud", zap.Int64("whmcs_id", invId))
		invNc, errGet := s.invoices.Get(ctx, ncInv.GetUuid())
		if errGet != nil {
			log.Warn("Failed to get invoice", zap.Error(errGet))
			return nil, status.Error(codes.NotFound, "Invoice not found")
		}
		if errVal := s.validateNocloudPayWithBalance(ctx, invNc, requester); errVal != nil {
			return nil, errVal
		}
		return s.executeNocloudPayWithBalance(ctx, invNc, log)
	}

	pending, err := s.hasPendingWhmcsSyncInvoice(ctx, requester)
	if err != nil {
		log.Error("Failed to check pending WHMCS sync invoices", zap.Error(err))
		return nil, status.Error(codes.Internal, "Internal error. Couldn't verify invoice state")
	}
	if pending {
		return nil, status.Error(codes.FailedPrecondition, "Invoice is being synchronized. Please try again in a few seconds.")
	}

	acc, err := s.accounts.Get(ctx, requester)
	if err != nil {
		log.Warn("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Account not found")
	}
	clientIdVal, ok := acc.GetData().AsMap()["whmcs_id"].(float64)
	if !ok {
		log.Warn("Failed to get client id", zap.Error(err))
		return nil, status.Error(codes.Internal, "Client not found")
	}
	clientId := int(clientIdVal)
	if inv.UserId != clientId {
		return nil, status.Error(codes.PermissionDenied, "No access to this invoice")
	}

	currConf := MakeCurrencyConf(log, &s.settingsClient)

	balance := acc.GetBalance()
	accCurrency := acc.Currency
	if accCurrency == nil {
		accCurrency = currConf.Currency
	}
	invCurrency := accCurrency

	if accCurrency.GetId() != invCurrency.GetId() {
		var convErr error
		balance, convErr = s.currencies.Convert(ctx, accCurrency, invCurrency, balance)
		if convErr != nil {
			log.Error("Failed to convert balance", zap.Error(convErr))
			return nil, status.Error(codes.Internal, "Failed to convert balance")
		}
	}

	rounded := graph.Round(balance, invCurrency.Precision, invCurrency.Rounding)
	if rounded < float64(inv.Balance) {
		return nil, notEnoughBalance()
	}

	if errPay := s.whmcsGateway.PayInvoice(ctx, int(invId), true); errPay != nil {
		log.Error("Failed to pay invoice", zap.Error(errPay))
		return nil, status.Error(codes.Internal, "Failed to perform payment with balance. Error: "+errPay.Error())
	}

	log.Debug("Generating transaction after whmcs invoice payment")
	noCancelCtx, runSuspendChecks := s.withDeferredSuspendChecks(context.WithoutCancel(ctx), log)
	trCtx, errTr := graph.BeginTransaction(noCancelCtx, s.db, driver.TransactionCollections{
		Exclusive: []string{schema.TRANSACTIONS_COL, schema.RECORDS_COL, schema.ACCOUNTS_COL, schema.INVOICES_COL},
	})
	if errTr != nil {
		log.Error("Failed to start transaction", zap.Error(errTr))
		return nil, status.Error(codes.Internal, "Failed to start transaction. Error: "+errTr.Error())
	}
	abort := func() {
		if errAbt := graph.AbortTransaction(trCtx, s.db); errAbt != nil {
			log.Error("Failed to abort transaction")
		}
	}
	commit := func() error {
		if errCmt := graph.CommitTransaction(trCtx, s.db); errCmt != nil {
			log.Error("Failed to commit transaction")
			return errCmt
		}
		runSuspendChecks()
		return nil
	}
	_, errTr = s.applyTransaction(ctxWithInternalAccess(trCtx), math.Min(balance, float64(inv.Balance)), requester, invCurrency, true, &applyTransactionMeta{
		TransactionType: "invoice payment",
		WhmcsInvoiceID:  invId,
		Description:     fmt.Sprintf("Payment for WHMCS invoice #%d", invId),
	})
	if errTr != nil {
		abort()
		log.Error("Failed to create transaction. INVOICE WAS PAID, ACTIONS WERE APPLIED, BUT USER HAVEN'T LOSE BALANCE", zap.Error(errTr))
		return nil, status.Error(codes.Internal, "Invoice was paid but still encountered an error. Error: "+errTr.Error())
	}
	if errTr = commit(); errTr != nil {
		log.Error("Failed to create transaction. INVOICE WAS PAID, ACTIONS WERE APPLIED, BUT USER HAVEN'T LOSE BALANCE", zap.Error(errTr))
		return nil, status.Error(codes.Internal, "Failed to commit transaction. Error: "+errTr.Error())
	}

	return connect.NewResponse(&pb.PayWithBalanceResponse{Success: true}), nil
}

func (s *BillingServiceServer) GetInvoicesCount(ctx context.Context, r *connect.Request[pb.GetInvoicesCountRequest]) (*connect.Response[pb.GetInvoicesCountResponse], error) {
	log := s.log.Named("GetInvoicesCount")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := r.Msg
	log.Debug("Request received", zap.Any("request", req), zap.String("requester", requester))

	acc := requester

	query := `FOR t IN @@invoices`
	vars := map[string]interface{}{
		"@invoices": schema.INVOICES_COL,
	}

	if req.Account != nil {
		acc = *req.Account
		node := driver.NewDocumentID(schema.ACCOUNTS_COL, acc)
		if !s.ca.HasAccess(ctx, requester, node, access.Level_ADMIN) && requester != req.GetAccount() {
			return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
		}
		query += ` FILTER t.account == @acc`
		vars["acc"] = acc
	} else {
		if !s.ca.HasAccess(ctx, requester, driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY), access.Level_ROOT) {
			query += ` FILTER t.account == @acc && t.status != @statusDraft && t.status != @statusTerm`
			vars["acc"] = acc
			vars["statusDraft"] = pb.BillingStatus_DRAFT
			vars["statusTerm"] = pb.BillingStatus_TERMINATED
		}
	}

	if req.GetFilters() != nil {
		var accountGroupUuids []interface{}
		var noGroup bool

		for key, value := range req.GetFilters() {
			if key == "payment" || key == "total" || key == "processed" || key == "created" || key == "returned" || key == "deadline" {
				values := value.GetStructValue().AsMap()
				if val, ok := values["from"]; ok {
					from := val.(float64)
					query += fmt.Sprintf(` FILTER t["%s"] >= %f`, key, from)
				}

				if val, ok := values["to"]; ok {
					to := val.(float64)
					query += fmt.Sprintf(` FILTER t["%s"] <= %f`, key, to)
				}
			} else if key == "number" {
				query += fmt.Sprintf(` FILTER t["%s"] LIKE "%s"`, key, "%"+value.GetStringValue()+"%")
			} else if key == "whmcs_invoice_id" {
				query += fmt.Sprintf(` FILTER t.meta["%s"] LIKE "%s"`, key, "%"+value.GetStringValue()+"%")
			} else if key == "search_param" {
				query += fmt.Sprintf(`
LET acc = DOCUMENT(@@accounts, t.account)
FILTER LOWER(t["number"]) LIKE LOWER("%s") || t._key LIKE "%s" || t.meta["whmcs_invoice_id"] LIKE "%s" || LOWER(acc.title) LIKE LOWER("%s") || LOWER(acc.data.email) LIKE LOWER("%s")`,
					"%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%", "%"+value.GetStringValue()+"%")
				vars["@accounts"] = schema.ACCOUNTS_COL
			} else if key == "currency" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER TO_NUMBER(t.currency.id) in @%s`, "currencyIds")
				vars["currencyIds"] = values
				log.Debug("Added currency filter", zap.Any("values", values), zap.String("query", query))
			} else if key == "instances" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER LENGTH(INTERSECTION(@%s, t.instances)) > 0`, "instancesUuids")
				vars["instancesUuids"] = values
			} else if key == "uuid" {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += ` FILTER t._key in @invoiceUuids`
				vars["invoiceUuids"] = values
			} else if key == "no_group" {
				noGroup = value.GetBoolValue()
			} else if key == "account_groups" {
				accountGroupUuids = value.GetListValue().AsSlice()
			} else {
				values := value.GetListValue().AsSlice()
				if len(values) == 0 {
					continue
				}
				query += fmt.Sprintf(` FILTER t["%s"] in @%s`, key, key)
				vars[key] = values
			}
		}

		if noGroup || len(accountGroupUuids) > 0 {
			vars["@accounts"] = schema.ACCOUNTS_COL
			query += ` LET _acc_grp = DOCUMENT(@@accounts, t.account)`
			var conditions []string
			if len(accountGroupUuids) > 0 {
				vars["account_groups"] = accountGroupUuids
				conditions = append(conditions, `(_acc_grp.account_group in @account_groups) || (_acc_grp.accountGroup in @account_groups)`)
			}
			if noGroup {
				conditions = append(conditions, `(IS_NULL(_acc_grp.account_group) OR _acc_grp.account_group == "") AND (IS_NULL(_acc_grp.accountGroup) OR _acc_grp.accountGroup == "")`)
			}
			query += ` FILTER ` + strings.Join(conditions, ` || `)
		}
	}

	query += ` RETURN t`

	log.Debug("Ready to retrieve invoices", zap.String("query", query), zap.Any("vars", vars))

	queryContext := driver.WithQueryCount(ctx)

	cursor, err := s.db.Query(queryContext, query, vars)
	if err != nil {
		log.Error("Failed to retrieve invoices", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to retrieve invoices")
	}
	defer cursor.Close()

	log.Info("invoices count", zap.Int64("count", cursor.Count()))

	resp := connect.NewResponse(&pb.GetInvoicesCountResponse{
		Total: uint64(cursor.Count()),
	})

	return resp, nil
}

func (s *BillingServiceServer) ChangeInvoiceNumber(ctx context.Context, r *connect.Request[pb.ChangeInvoiceNumberRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("ChangeInvoiceNumber")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := r.Msg
	log.Debug("Request received", zap.Any("req", req), zap.String("requester", requester))
	ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	ok := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}
	if req.NewNumber == "" {
		return nil, status.Error(codes.InvalidArgument, "New number cannot be empty")
	}
	if err := s.invoices.Patch(ctx, req.Invoice, map[string]any{
		"number": req.NewNumber,
	}); err != nil {
		return nil, status.Error(codes.Internal, "Internal error")
	}
	invoice, err := s.invoices.Get(ctx, req.Invoice)
	if err != nil {
		return connect.NewResponse(&pb.Invoice{}), nil
	}
	return connect.NewResponse(invoice.Invoice), nil
}

func (s *BillingServiceServer) UpdateInvoice(ctx context.Context, r *connect.Request[pb.UpdateInvoiceRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("UpdateInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := r.Msg.Invoice
	ignoreNulls := r.Msg.IgnoreNullFields
	log.Debug("Request received", zap.Any("invoice", req), zap.String("requester", requester))

	invConf := MakeInvoicesConf(log, &s.settingsClient)
	includeTaxInPrices := invConf.TaxIncluded

	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "Invoice is nil")
	}
	if req.GetStatus() == pb.BillingStatus_BILLING_STATUS_UNKNOWN {
		req.Status = pb.BillingStatus_DRAFT
	}
	if req.GetType() == pb.ActionType_ACTION_TYPE_UNKNOWN {
		req.Type = pb.ActionType_NO_ACTION
	}
	if req.TaxOptions == nil {
		req.TaxOptions = &pb.TaxOptions{}
	}
	req.TaxOptions.TaxIncluded = includeTaxInPrices

	ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	ok := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}

	t, err := s.invoices.Get(ctx, req.GetUuid())
	if err != nil {
		log.Error("Failed to get invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get invoice")
	}
	if invoicesEqual(req, t.Invoice, ignoreNulls) {
		log.Info("Invoice unchanged. Skip", zap.Any("invoice", t.GetUuid()))
		return connect.NewResponse(t.Invoice), nil
	}
	t.Currency = &pb.Currency{Id: t.Currency.GetId()}
	old := proto.Clone(t.Invoice).(*pb.Invoice)

	if req.GetPayment() != 0 && t.GetPayment() != 0 {
		t.Payment = req.GetPayment()
	}
	if req.GetProcessed() != 0 && t.GetProcessed() != 0 {
		t.Processed = req.GetProcessed()
	}
	if req.GetReturned() != 0 && t.GetReturned() != 0 {
		t.Returned = req.GetReturned()
	}
	if req.GetCreated() != 0 {
		t.Created = req.GetCreated()
	}
	t.Deadline = req.GetDeadline()
	t.Uuid = req.GetUuid()
	t.Status = req.GetStatus()
	t.Account = req.GetAccount()
	t.Type = req.GetType()
	t.Properties = req.GetProperties()
	if req.Meta != nil {
		t.Meta = req.GetMeta()
	}
	var diffTax = t.GetTaxOptions().GetTaxRate() != req.GetTaxOptions().GetTaxRate()
	t.TaxOptions = req.GetTaxOptions()

	if t.Account == "" {
		return nil, status.Error(codes.InvalidArgument, "Missing account")
	}

	if req.Instances != nil {
		if !slices.Equal(t.GetInstances(), req.GetInstances()) {
			for _, i := range req.GetInstances() {
				if exists, err := s.instances.Exists(ctx, i); err != nil || !exists {
					log.Error("Given linked instance dont exists", zap.String("instance", i), zap.Error(err))
					return nil, status.Error(codes.InvalidArgument, "Instance you want to link do not exist")
				}
			}
		}
	}

	if req.Items != nil || !ignoreNulls || diffTax {
		var items = t.GetItems()
		if req.Items != nil {
			items = req.GetItems()
		}
		cur, err := s.currencies.Get(ctx, t.Currency.GetId())
		if err != nil {
			log.Error("Failed to get currency", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to get currency")
		}
		var newTotal, newSubtotal float64
		for _, item := range items {
			price := graph.Round(item.GetPrice(), cur.Precision, cur.Rounding)
			item.Price = price
			if item.GetApplyTax() {
				if includeTaxInPrices {
					priceRaw := price / (1 + t.GetTaxOptions().GetTaxRate())
					newTotal += price * float64(item.GetAmount())
					newSubtotal += priceRaw * float64(item.GetAmount())
				} else {
					priceTaxed := price + price*t.GetTaxOptions().GetTaxRate()
					newTotal += priceTaxed * float64(item.GetAmount())
					newSubtotal += price * float64(item.GetAmount())
				}
			} else {
				newTotal += price * float64(item.GetAmount())
				newSubtotal += price * float64(item.GetAmount())
			}
		}
		t.Total = graph.Round(newTotal, cur.Precision, cur.Rounding)
		t.Subtotal = graph.Round(newSubtotal, cur.Precision, cur.Rounding)
	}

	if req.PaymentGateway != "" && req.PaymentGateway != t.PaymentGateway {
		gws, err := s.pgs.List(ctx, true)
		if err != nil {
			log.Error("Failed to list payment gateways", zap.Error(err))
			return nil, status.Error(codes.Internal, "Failed to list payment gateways. "+err.Error())
		}
		var found bool
		for _, gw := range gws {
			if gw.GetKey() == req.PaymentGateway && gw.GetEnabled() {
				found = true
				break
			}
		}
		if !found {
			return nil, status.Error(codes.Internal, "Provided payment gateways not found or disabled")
		}
		t.PaymentGateway = req.PaymentGateway
	}

	vars := map[string]interface{}{}
	query := fmt.Sprintf("UPDATE @invoice WITH {")
	if req.Transactions != nil || !ignoreNulls {
		query += ` transactions: @transactions,`
		vars["transactions"] = req.GetTransactions()
	}
	if req.Items != nil || !ignoreNulls {
		query += ` items: @items,`
		vars["items"] = req.GetItems()
	}
	if req.Instances != nil || !ignoreNulls {
		query += ` instances: @instances,`
		vars["instances"] = req.GetInstances()
	}
	if req.Instances != nil || !ignoreNulls {
		query += ` instances: @instances,`
		vars["instances"] = req.GetInstances()
	}
	if req.TaxOptions != nil || !ignoreNulls {
		query += ` tax_options: @tax_options,`
		if req.GetTaxOptions().GetTaxRate() == 0 && !req.GetTaxOptions().GetTaxIncluded() {
			vars["tax_options"] = nil
		} else {
			vars["tax_options"] = req.GetTaxOptions()
		}
	}
	query += " } IN @@invoices OPTIONS { keepNull: false } "
	vars["invoice"] = t.GetUuid()
	vars["@invoices"] = schema.INVOICES_COL
	// Update + patch transaction
	if ctx, err = graph.BeginTransaction(ctx, s.db, driver.TransactionCollections{
		Write: []string{schema.INVOICES_COL},
	}); err != nil {
		log.Error("Failed to start transaction", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to start transaction")
	}
	abort := func() {
		if err := graph.AbortTransaction(ctx, s.db); err != nil {
			log.Error("Failed to abort transaction")
		}
	}
	upd, err := s.invoices.Update(ctx, t)
	if err != nil {
		abort()
		log.Error("Failed to update invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to update invoice")
	}
	if _, err = s.db.Query(ctx, query, vars); err != nil {
		abort()
		log.Error("Failed to patch invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to update invoice")
	}
	if upd, err = s.invoices.Get(ctx, t.GetUuid()); err != nil {
		abort()
		log.Error("Failed to get updated invoice", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get updated invoice")
	}
	if err = graph.CommitTransaction(ctx, s.db); err != nil {
		abort()
		log.Error("Failed to commit transaction", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to commit transaction")
	}

	if err = s.invoicesPublisher(&epb.Event{
		Uuid: old.GetUuid(),
		Key:  billing.InvoiceUpdated,
		Data: map[string]*structpb.Value{
			"gw-callback": structpb.NewBoolValue(payments.GetGatewayCallbackValue(ctx, r.Header())),
			"old_status":  structpb.NewNumberValue(float64(old.Status)),
			"send_email":  structpb.NewBoolValue(r.Msg.GetIsSendEmail()),
		},
	}); err != nil {
		log.Error("Failed to publish invoice update", zap.Error(err))
	}

	diff, _ := jsondiff.Compare(upd.Invoice, old)
	nocloud.Log(log, &elpb.Event{
		Uuid:      upd.GetUuid(),
		Entity:    "Invoices",
		Action:    "update",
		Scope:     "database",
		Rc:        0,
		Ts:        time.Now().Unix(),
		Snapshot:  &elpb.Snapshot{Diff: diff.String()},
		Requestor: requester,
	})

	log.Info("Invoice updated", zap.Any("invoice", t.GetUuid()))
	return connect.NewResponse(upd.Invoice), nil
}

func (s *BillingServiceServer) GetInvoice(ctx context.Context, r *connect.Request[pb.Invoice]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("GetInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := r.Msg
	log.Debug("Request received", zap.Any("invoice", req), zap.String("requester", requester))

	ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	ok := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}

	t, err := s.invoices.Get(ctx, req.GetUuid())
	if err != nil {
		return nil, err
	}

	conf := MakeInvoicesConf(s.log, &s.settingsClient)
	if t.Properties == nil {
		t.Properties = &pb.AdditionalProperties{}
	}
	if conf.ForceRequirePhoneVerification {
		t.Properties.PhoneVerificationRequired = true
	}

	return connect.NewResponse(t.Invoice), nil
}

func (s *BillingServiceServer) GetInvoiceSettingsTemplateExample(_ context.Context, _req *connect.Request[pb.GetInvoiceSettingsTemplateExampleRequest]) (*connect.Response[pb.GetInvoiceSettingsTemplateExampleResponse], error) {
	log := s.log.Named("GetInvoiceSettingsTemplateExample")
	req := _req.Msg
	log.Debug("Request received")

	example := s.invoices.ParseNumberIntoTemplate(req.Template, 1, time.Now())
	newExample := s.invoices.ParseNumberIntoTemplate(req.NewTemplate, 1, time.Now())
	var renewalExample string
	if req.IssueRenewalInvoiceAfter > 0 && req.IssueRenewalInvoiceAfter < 1 {
		monthDur := time.Duration(86400*30*(1-req.IssueRenewalInvoiceAfter)) * time.Second
		renewalExample = fmt.Sprintf("**FOR MONTHLY PERIOD** Invoice will be issued before: %s", monthDur.String())
	} else if req.IssueRenewalInvoiceAfter == 1 {
		renewalExample = fmt.Sprintf("Invoice will be issued right after instance expiration")
	} else {
		monthDur := time.Duration(86400*30*0.1) * time.Second
		renewalExample = fmt.Sprintf("Value must be (0:1]. Using default 0.9. **FOR MONTHLY PERIOD** Invoice will be issued before: %s", monthDur.String())
	}
	return connect.NewResponse(&pb.GetInvoiceSettingsTemplateExampleResponse{TemplateExample: example, NewTemplateExample: newExample, IssueRenewalInvoiceAfterExample: renewalExample}), nil
}

func (s *BillingServiceServer) Pay(ctx context.Context, _req *connect.Request[pb.PayRequest]) (*connect.Response[pb.PayResponse], error) {
	log := s.log.Named("Pay")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := _req.Msg
	log.Debug("Request received")

	inv, err := s.invoices.Get(ctx, req.InvoiceId)
	if err != nil {
		log.Warn("Error getting invoice", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Internal error or not found")
	}

	if requester != inv.Account {
		ns := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
		if isRoot := s.ca.HasAccess(ctx, requester, ns, access.Level_ROOT); !isRoot {
			return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
		}
	}

	if slices.Contains([]pb.BillingStatus{pb.BillingStatus_CANCELED, pb.BillingStatus_TERMINATED,
		pb.BillingStatus_BILLING_STATUS_UNKNOWN, pb.BillingStatus_DRAFT}, inv.GetStatus()) {
		return nil, status.Error(codes.InvalidArgument, "Can't pay this invoice. Try again later or contact support")
	}

	acc, err := s.accounts.Get(ctx, inv.Account)
	if err != nil {
		log.Error("Error getting account", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Internal error")
	}

	if err = checkAdditionalProperties(MakeInvoicesConf(log, &s.settingsClient), *inv, acc); err != nil {
		return nil, status.Error(codes.FailedPrecondition, "Failed to pay invoice. Error: "+err.Error())
	}

	uri, err := payments.GetPaymentGateway(acc.GetPaymentsGateway()).PaymentURI(ctx, inv.Invoice)
	if err != nil {
		log.Error("Error getting payment uri", zap.Error(err))
		return nil, status.Error(codes.Internal, "Internal error")
	}

	return connect.NewResponse(&pb.PayResponse{PaymentLink: uri}), nil
}

func (s *BillingServiceServer) CreateTopUpBalanceInvoice(ctx context.Context, _req *connect.Request[pb.CreateTopUpBalanceInvoiceRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("CreateTopUpBalanceInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := _req.Msg
	log.Debug("Request received")

	if req.GetSum() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "Sum must be greater than 0")
	}

	invConf := MakeInvoicesConf(log, &s.settingsClient)

	acc, err := s.accounts.GetAccountOrOwnerAccountIfPresent(ctx, requester)
	if err != nil {
		log.Error("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account")
	}
	tax := acc.GetTaxRate()

	ivnToCreate := &pb.Invoice{
		Deadline: time.Now().Add(72 * time.Hour).Unix(),
		Status:   pb.BillingStatus_UNPAID,
		Account:  acc.GetUuid(),
		Total:    req.GetSum(),
		Type:     pb.ActionType_BALANCE,
		Items: []*pb.Item{
			{
				Amount:      1,
				Unit:        "Pcs",
				Price:       req.GetSum(),
				Description: invConf.TopUpItemMessage,
				ApplyTax:    true,
			},
		},
		Meta: map[string]*structpb.Value{
			"creator": structpb.NewStringValue(requester),
		},
		TaxOptions: &pb.TaxOptions{
			TaxRate: tax,
		},
	}

	if acc.Currency != nil {
		ivnToCreate.Currency = acc.Currency
	}

	return s.CreateInvoice(ctxWithInternalAccess(ctx), connect.NewRequest(&pb.CreateInvoiceRequest{
		IsSendEmail: true,
		Invoice:     ivnToCreate,
	}))
}

func (s *BillingServiceServer) SendInvoiceEmail(ctx context.Context, _req *connect.Request[pb.SendInvoiceEmailRequest]) (*connect.Response[pb.SendInvoiceEmailResponse], error) {
	log := s.log.Named("SendInvoiceEmail")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	req := _req.Msg
	log.Debug("Request received", zap.String("invoice", req.InvoiceUuid))
	invConf := MakeInvoicesConf(log, &s.settingsClient)

	rootNs := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	rootAccess := s.ca.HasAccess(ctx, requester, rootNs, access.Level_ROOT)
	if !rootAccess && !hasInternalAccess(ctx) {
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}
	inv, err := s.invoices.Get(ctx, req.InvoiceUuid)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	acc, err := s.accounts.Get(ctx, inv.GetAccount())
	if err != nil {
		log.Error("Failed to get account", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get account")
	}

	if acc.GetPaymentsGateway() == "nocloud" {
		accGroup, err := s.accounts.GetAccountClientGroup(ctx, acc.GetUuid())
		if err != nil {
			log.Error("Failed to get account group", zap.Error(err))
			return nil, status.Error(codes.Internal, "failed to get account group")
		}
		if err := s.SendEmailEvent("invoice_published", inv.Account, formatInvoiceData(inv.Invoice, accGroup, invConf)); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to send email: %s", err.Error()))
		}
	} else {
		whmcsGateway, ok := payments.GetPaymentGateway("whmcs").(*whmcs_gateway.WhmcsGateway)
		if !ok {
			return nil, status.Error(codes.Internal, "no whmcs gateway")
		}
		whmcsInvoiceId, ok := whmcs_gateway.GetWhmcsInvoiceId(inv.Invoice)
		if !ok {
			return nil, status.Error(codes.Internal, "no whmcs invoice id")
		}
		if err = whmcsGateway.SendEmail(ctx, "Invoice Created", whmcsInvoiceId, nil); err != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("failed to send email: %s", err.Error()))
		}
	}

	return connect.NewResponse(&pb.SendInvoiceEmailResponse{}), nil
}

const bitrixDomainResourceKey = "bitrix_domain"

const (
	billingMonthSecs = 3600 * 24 * 30
	billingDaySecs   = 3600 * 24
)

type invoiceLineInstance interface {
	GetTitle() string

	GetResources() map[string]*structpb.Value
	GetConfig() map[string]*structpb.Value
}

func invoiceLineServiceName(invoicePrefix, productTitle string, inst invoiceLineInstance) string {
	name := strings.TrimSpace(fmt.Sprintf("%s%s", invoicePrefix, productTitle))
	if inst != nil {
		title := strings.TrimSpace(inst.GetTitle())
		// A plan with an invoice prefix names the line itself: an instance named
		// after its product would only repeat it ("AI СТАРТ - AI СТАРТ").
		if strings.TrimSpace(invoicePrefix) != "" && title == strings.TrimSpace(productTitle) {
			title = ""
		}
		if title != "" {
			name = fmt.Sprintf("%s - %s", name, title)
		}
	}
	return name
}

func invoiceDateNum(d int) string {
	if d < 10 {
		return fmt.Sprintf("0%d", d)
	}
	return fmt.Sprintf("%d", d)
}

func computeBillingUntilDate(expire, period, started int64) time.Time {
	expireDate := time.Unix(expire, 0)
	var untilDate time.Time
	if period == billingMonthSecs {
		if started > 0 {
			untilDate = time.Unix(per.GetNextDate(expire, per.BillingMonth, started), 0)
		} else {
			untilDate = expireDate.AddDate(0, 1, 0)
		}
	} else {
		untilDate = expireDate.Add(time.Duration(period) * time.Second)
	}
	if untilDate.Unix()-expireDate.Unix() > billingDaySecs {
		untilDate = untilDate.AddDate(0, 0, -1)
	}
	return untilDate
}

func formatInvoiceLineDescription(invoicePrefix, productTitle string, inst invoiceLineInstance, expireDate, untilDate time.Time) string {
	name := invoiceLineServiceName(invoicePrefix, productTitle, inst)
	dates := fmt.Sprintf("%s.%s.%d - %s.%s.%d",
		invoiceDateNum(expireDate.Day()), invoiceDateNum(int(expireDate.Month())), expireDate.Year(),
		invoiceDateNum(untilDate.Day()), invoiceDateNum(int(untilDate.Month())), untilDate.Year())
	if portal := bitrixPortalFromInvoiceLineInstance(inst); portal != "" {
		return strings.TrimSpace(fmt.Sprintf("%s (%s) (%s)", name, portal, dates))
	}
	return strings.TrimSpace(fmt.Sprintf("%s (%s)", name, dates))
}

func formatInvoiceLineDescriptionWithoutDates(invoicePrefix, productTitle string, inst invoiceLineInstance) string {
	name := invoiceLineServiceName(invoicePrefix, productTitle, inst)
	if portal := bitrixPortalFromInvoiceLineInstance(inst); portal != "" {
		return fmt.Sprintf("%s (%s)", name, portal)
	}
	return name
}

func stringFromStructpbValue(v *structpb.Value) string {
	if v == nil {
		return ""
	}
	if s := strings.TrimSpace(v.GetStringValue()); s != "" {
		return s
	}
	iface := v.AsInterface()
	if iface == nil {
		return ""
	}
	if s, ok := iface.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(iface))
}

func bitrixPortalFromInstanceMaps(resources, config map[string]*structpb.Value) string {
	if resources != nil {
		if v, ok := resources[bitrixDomainResourceKey]; ok {
			if s := stringFromStructpbValue(v); s != "" {
				return s
			}
		}
	}
	if config != nil {
		if v, ok := config[bitrixDomainResourceKey]; ok {
			if s := stringFromStructpbValue(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func bitrixPortalFromInvoiceLineInstance(inst invoiceLineInstance) string {
	if inst == nil {
		return ""
	}
	return bitrixPortalFromInstanceMaps(inst.GetResources(), inst.GetConfig())
}

func (s *BillingServiceServer) CreateRenewalInvoice(ctx context.Context, _req *connect.Request[pb.CreateRenewalInvoiceRequest]) (*connect.Response[pb.Invoice], error) {
	log := s.log.Named("CreateRenewalInvoice")
	requester := ctx.Value(nocloud.NoCloudAccount).(string)
	requesterId := driver.NewDocumentID(schema.ACCOUNTS_COL, requester)
	req := _req.Msg
	log = log.With(zap.String("instance", req.GetInstance()), zap.String("requester", requester))
	log.Debug("Request received")

	currencyConf := MakeCurrencyConf(log, &s.settingsClient)

	if !s.ca.HasAccess(ctx, requester, driver.NewDocumentID(schema.INSTANCES_COL, req.GetInstance()), access.Level_ADMIN) {
		log.Warn("Not enough access rights")
		return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
	}

	inst, err := s.instances.GetWithAccess(ctx, requesterId, req.GetInstance())
	if err != nil {
		log.Error("Failed to get instance", zap.Error(err))
		return nil, status.Error(codes.Internal, "Failed to get instance")
	}

	res, err := s.instances.GetGroup(ctx, driver.NewDocumentID(schema.INSTANCES_COL, inst.GetUuid()).String())
	if err != nil || res.Group == nil || res.SP == nil {
		log.Error("Error getting instance group or sp", zap.Error(err), zap.Any("group", res.Group), zap.Any("sp", res.SP))
		return nil, status.Error(codes.Internal, "Error getting instance group or sp")
	}

	log = log.With(zap.String("driver", res.SP.GetType()))

	client, ok := s.drivers[res.SP.GetType()]
	if !ok {
		log.Error("Error getting driver. Driver not registered")
		return nil, status.Error(codes.Internal, "Error getting driver. Driver not registered")
	}

	resp, err := client.GetExpiration(ctx, &driverpb.GetExpirationRequest{
		Instance:         inst.Instance,
		ServicesProvider: res.SP,
	})
	if err != nil {
		log.Error("Error getting expiration", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error getting expiration")
	}
	records := resp.GetRecords()
	log.Info("Got expiration records", zap.Any("records", records))

	periods := make([]int64, 0)
	expirings := make([]int64, 0)
	_processed := 0
	_expiring := 0
	for _, r := range records {
		if r.Product == "" {
			continue
		}
		periods = append(periods, r.Period)
		expirings = append(expirings, r.Expires)
		_expiring++
		_processed++
	}

	if len(periods) == 0 || len(expirings) == 0 {
		log.Error("Error getting periods or expirings. No data")
		return nil, status.Error(codes.Internal, "Error getting periods or expirings. No data")
	}

	if _processed > _expiring {
		log.Warn("WARN. Instance gonna be renewed asynchronously. Product, resources or addons has different periods")
	}

	initCost, _ := s.instances.CalculateInstanceEstimatePrice(inst.Instance, false)
	_, summary, err := s.promocodes.GetDiscountPriceByInstance(inst.Instance, false, true)
	if err != nil {
		log.Error("Error calculating instance estimate price", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error calculating instance estimate price")
	}

	acc, err := s.instances.GetInstanceOwner(ctx, req.GetInstance())
	if err != nil {
		log.Error("Error getting instance owner", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error getting instance owner")
	}
	acc, err = s.accounts.GetAccountOrOwnerAccountIfPresent(ctx, acc.GetUuid())
	if err != nil {
		log.Error("Error getting instance owner when getting subaccount", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error getting instance owner")
	}

	if acc.Currency == nil {
		acc.Currency = currencyConf.Currency
	}
	rate, _, err := s.currencies.GetExchangeRate(ctx, currencyConf.Currency, acc.Currency)
	if err != nil {
		log.Error("Error getting exchange rate", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error getting exchange rate")
	}

	now := time.Now().Unix()
	initCost *= rate
	slices.Sort(periods)
	slices.Sort(expirings)
	period := periods[len(periods)-1]
	expire := expirings[0]
	expireDate := time.Unix(expire, 0)

	forbiddenStatuses := []pb.BillingStatus{pb.BillingStatus_BILLING_STATUS_UNKNOWN, pb.BillingStatus_DRAFT,
		pb.BillingStatus_CANCELED, pb.BillingStatus_TERMINATED, pb.BillingStatus_RETURNED}
	existingInv, err := s.invoices.GetByExpiration(ctx, expire, inst.GetUuid(), forbiddenStatuses)
	if err != nil {
		if !errors.Is(err, graph.ErrNotFound) {
			log.Error("Error getting invoice by expiration", zap.Error(err))
			return nil, status.Error(codes.Internal, "Internal error")
		}
	} else {
		response := connect.NewResponse(existingInv.Invoice)
		return response, nil
	}

	var untilDate time.Time
	untilDate = computeBillingUntilDate(expire, period, func() int64 {
		if inst.GetMeta() != nil {
			return inst.GetMeta().Started
		}
		return 0
	}())

	var dueDate = expire
	if dueDate < now {
		dueDate = now + period/2
	}

	bp := inst.GetBillingPlan()
	product, hasProduct := bp.GetProducts()[inst.GetProduct()]
	if !hasProduct {
		log.Warn("Product not found in billing plan", zap.String("product", inst.GetProduct()))
	}
	invoicePrefixVal, _ := bp.GetMeta()["prefix"]
	invoicePrefix := invoicePrefixVal.GetStringValue() + " "
	productTitle := product.GetTitle() + " "

	renewDescription := formatInvoiceLineDescription(invoicePrefix, productTitle, inst, expireDate, untilDate)

	tax := acc.GetTaxRate()
	invCost := initCost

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
	items := []*pb.Item{
		{
			Description: renewDescription,
			Amount:      1,
			Unit:        "Pcs",
			Price:       invCost,
			ApplyTax:    true,
		},
	}
	items = append(items, promoItems...)
	billingData := graph.BillingData{
		RenewalData: map[string]graph.RenewalData{
			inst.GetUuid(): {
				ExpirationTs: expire,
			},
		},
	}
	inv := &pb.Invoice{
		Status:    pb.BillingStatus_UNPAID,
		Items:     items,
		Total:     invCost,
		Type:      pb.ActionType_INSTANCE_RENEWAL,
		Instances: []string{inst.GetUuid()},
		Created:   now,
		Deadline:  dueDate, // Until when invoice should be paid
		Account:   acc.GetUuid(),
		Currency:  acc.Currency,
		Meta: map[string]*structpb.Value{
			"creator":      structpb.NewStringValue(requester),
			"auto_created": structpb.NewBoolValue(true),
		},
		TaxOptions: &pb.TaxOptions{
			TaxRate: tax,
		},
		Properties: &pb.AdditionalProperties{
			PhoneVerificationRequired: bp.GetProperties().GetPhoneVerificationRequired(),
			EmailVerificationRequired: bp.GetProperties().GetEmailVerificationRequired(),
		},
	}
	inv = graph.SetInvoiceBillingData(inv, &billingData)

	if val, ok := ctx.Value("create_as_draft").(bool); ok && val {
		inv.Status = pb.BillingStatus_DRAFT
	}

	created, err := s.CreateInvoice(ctxWithInternalAccess(ctx), connect.NewRequest(&pb.CreateInvoiceRequest{
		IsSendEmail: true,
		Invoice:     inv,
	}))
	if err != nil {
		return created, err
	}
	// A forced date (the first invoice of a trial) stands for the invoice just
	// made. Left in place, the renewal cron would issue the next period's
	// invoice on that date as well, a month early.
	if forcedRenewInvoiceSettled(inst.Instance, created.Msg) {
		zero := int64(0)
		if err := s.instances.SetForcedRenewInvoice(ctx, inst.Instance, &zero); err != nil {
			log.Error("Failed to clear the forced renewal invoice date", zap.Error(err))
		}
	}
	return created, nil
}

// forcedRenewInvoiceSettled says whether a renewal invoice made by hand takes
// the place of the instance's forced renewal invoice: the instance has one
// pending and the invoice is a real one, not a draft.
func forcedRenewInvoiceSettled(inst *ipb.Instance, inv *pb.Invoice) bool {
	if inv == nil || inv.GetStatus() == pb.BillingStatus_DRAFT {
		return false
	}
	return inst.GetMeta().GetNextForcedRenewInvoice() > 0
}

func (s *BillingServiceServer) _HandleGetSingleInvoice(ctx context.Context, acc, uuid string) (*connect.Response[pb.Invoices], error) {
	tr, err := s.invoices.Get(ctx, uuid)
	if err != nil {
		return nil, status.Error(codes.NotFound, "Invoice doesn't exist")
	}

	if ok := s.ca.HasAccess(ctx, acc, driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY), access.Level_ROOT); !ok {
		if ok := s.ca.HasAccess(ctx, acc, driver.NewDocumentID(schema.ACCOUNTS_COL, tr.Account), access.Level_ADMIN); !ok && acc != tr.GetAccount() {
			return nil, status.Error(codes.PermissionDenied, "Not enough Access Rights")
		}
	}

	conf := MakeInvoicesConf(s.log, &s.settingsClient)
	if tr.Properties == nil {
		tr.Properties = &pb.AdditionalProperties{}
	}
	if conf.ForceRequirePhoneVerification {
		tr.Properties.PhoneVerificationRequired = true
	}

	resp := connect.NewResponse(&pb.Invoices{Pool: []*pb.Invoice{tr.Invoice}})

	return resp, nil
}

func (s *BillingServiceServer) startBundledEmptyInstances(log *zap.Logger, inv *graph.Invoice) {
	if inv == nil || inv.GetType() != pb.ActionType_INSTANCE_START {
		return
	}
	ctx := ctxWithRoot(context.Background())
	for _, i := range inv.GetInstances() {
		if i == "" {
			continue
		}
		inst, err := s.instances.GetWithAccess(ctx, driver.NewDocumentID(schema.ACCOUNTS_COL, schema.ROOT_ACCOUNT_KEY), i)
		if err != nil || inst.Instance == nil {
			log.Error("Failed to load hosting for bundled start", zap.Error(err), zap.String("instance", i))
			continue
		}
		uuid := inst.GetData()["empty_instance"].GetStringValue()
		if uuid == "" {
			continue
		}
		startReq := connect.NewRequest(&ipb.StartRequest{Id: uuid})
		startReq.Header().Set("Authorization", "Bearer "+s.rootToken)
		if _, err := s.instancesClient.Start(ctx, startReq); err != nil && !bundledInstanceAlreadyStarted(err) {
			log.Error("Failed to start bundled empty instance", zap.Error(err), zap.String("instance", uuid))
		}
	}
}

func bundledInstanceAlreadyStarted(err error) bool {
	if err == nil {
		return false
	}
	if connect.CodeOf(err) == connect.CodeFailedPrecondition || status.Code(err) == codes.FailedPrecondition {
		return true
	}
	return strings.Contains(err.Error(), "already has auto_start enabled")
}

func (s *BillingServiceServer) applyInstanceStartCredit(ctx context.Context, log *zap.Logger, inst *ipb.Instance, defCurr *pb.Currency, instanceID string) error {
	acc, err := s.instances.GetInstanceOwner(ctx, instanceID)
	if err != nil {
		return err
	}
	cost, _, err := s.promocodes.GetDiscountPriceByInstance(inst, true, true)
	if err != nil {
		return fmt.Errorf("failed to get instance price: %w", err)
	}
	// Accounts without a currency are billed in the default one.
	accCurr := acc.GetCurrency()
	if accCurr == nil {
		accCurr = defCurr
	}
	cost, err = s.currencies.Convert(ctx, defCurr, accCurr, cost)
	if err != nil {
		log.Error("Failed to convert cost", zap.Error(err))
		return fmt.Errorf("failed to convert cost: %w", err)
	}
	if _, err = s.applyTransaction(ctx, -cost, acc.GetUuid(), accCurr, false, &applyTransactionMeta{
		TransactionType: "transaction top-up",
		InstanceUUID:    instanceID,
		Description:     fmt.Sprintf("Instance start balance credit (%s)", instanceID),
	}); err != nil {
		return fmt.Errorf("failed to apply transaction: %w", err)
	}
	return nil
}

func (s *BillingServiceServer) executePostPaidActions(ctx context.Context, log *zap.Logger, inv *graph.Invoice, defCurr *pb.Currency) (*graph.Invoice, error) {

	switch inv.GetType() {
	case pb.ActionType_BALANCE:
		tr, err := s.applyTransaction(ctx, -inv.GetSubtotal(), inv.GetAccount(), inv.GetCurrency(), false, metaForTopUpInvoicePaid(inv))
		if err != nil {
			return inv, fmt.Errorf("failed to apply transaction: %w", err)
		}
		if inv.Transactions == nil {
			inv.Transactions = make([]string, 0)
		}
		if tr != nil {
			inv.Transactions = append(inv.Transactions, tr.GetUuid())
		}
		if err = s.accounts.InvalidateBalanceEvents(ctx, inv.GetAccount()); err != nil {
			s.log.Error("Failed to invalidate balance events for user", zap.Error(err), zap.String("account", inv.GetAccount()))
		}

	case pb.ActionType_INSTANCE_START:
		for _, i := range inv.GetInstances() {
			if i == "" {
				continue
			}
			log := log.With(zap.String("instance", i))

			instOld, err := s.instances.GetWithAccess(ctx, driver.NewDocumentID(schema.ACCOUNTS_COL, schema.ROOT_ACCOUNT_KEY), i)
			if err != nil || instOld.Instance == nil {
				log.Error("Failed to get instance to start", zap.Error(err))
				return nil, fmt.Errorf("failed to get instance to start: %w", err)
			}
			instOld.Uuid = instOld.Key
			// Set auto_start to true. After next driver monitoring instance will be started
			instNew := graph.Instance{
				Instance: proto.Clone(instOld.Instance).(*ipb.Instance),
			}
			cfg := instNew.Config
			if cfg == nil {
				cfg = map[string]*structpb.Value{}
			}
			cfg["auto_start"] = structpb.NewBoolValue(true)
			instNew.Config = cfg

			// The credit is spendable, so a second invoice can be paid with it
			// before the driver writes the real period. Prepaid static drivers
			// already skip a period whose last_monitoring is in the future, so
			// the invoice itself opens that period and nothing is returned.
			if instNew.GetData()[startPeriodGrantedKey].GetBoolValue() {
				log.Info("Prepaid period already granted, skipping start balance credit")
			} else {
				credit, driverType, err := s.instanceStartCreditsBalance(ctx, instNew.Instance)
				if err != nil {
					log.Error("Failed to decide start payment", zap.Error(err))
					return inv, err
				}
				if credit {
					log.Info("Applying instance start balance credit", zap.String("driver", driverType))
					if err := s.applyInstanceStartCredit(ctx, log, instOld.Instance, defCurr, i); err != nil {
						return inv, err
					}
				} else {
					log.Info("Granting prepaid period instead of start balance credit", zap.String("driver", driverType))
					grantStartPeriod(instNew.Instance, time.Now().Unix())
				}
			}

			// Update instance in the end due to publish operations inside
			if err := s.instances.Update(ctx, "", instNew.Instance, instOld.Instance); err != nil {
				log.Error("Failed to update instance", zap.Error(err))
				return nil, fmt.Errorf("failed to update instance: %w", err)
			}
		}

	case pb.ActionType_INSTANCE_RENEWAL:
		_z := 0
		errs := &_z
		m := &sync.Mutex{}
		g := &errgroup.Group{}
		for _, i := range inv.GetInstances() {
			id := i
			g.Go(func() error {
				if s.renewalAlreadyApplied(ctx, log, inv, id) {
					return nil
				}
				if err := s.instanceCommandsPub(&epb.Event{
					Uuid: id,
					Key:  services_registry.CommandInstanceInvoke,
					Type: "free_renew",
				}); err != nil {
					m.Lock()
					*errs = *errs + 1
					m.Unlock()
					return err
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			if *errs == len(inv.GetInstances()) {
				return inv, fmt.Errorf("failed to publish free_renew command: %w", err)
			}
			log.Error("FATAL: somehow published only some of free_renew commands", zap.Error(err), zap.Int("errs", *errs), zap.Int("instances", len(inv.GetInstances())))
			return inv, ps.NoNackErr(fmt.Errorf("failed to publish free_renew command for some instances, but not for all: %w", err))
		}
	}

	return inv, nil
}

func (s *BillingServiceServer) renewalAlreadyApplied(ctx context.Context, log *zap.Logger, inv *graph.Invoice, instanceID string) bool {
	billed := billedRenewalExpiration(inv, instanceID)
	if billed <= 0 {
		return false
	}
	inst, err := s.instances.GetWithAccess(ctx, driver.NewDocumentID(schema.ACCOUNTS_COL, schema.ROOT_ACCOUNT_KEY), instanceID)
	if err != nil || inst.Instance == nil {
		log.Warn("Could not compare service expiration, renewing anyway", zap.String("instance", instanceID), zap.Error(err))
		return false
	}
	if !serviceExpirationAhead(inst.Instance, billed) {
		return false
	}
	log.Info("Service is already renewed past this invoice, not extending it again",
		zap.String("instance", instanceID), zap.Int64("invoice_expiration", billed))
	return true
}

func billedRenewalExpiration(inv *graph.Invoice, instanceID string) int64 {
	if inv == nil {
		return 0
	}
	b := inv.BillingData()
	if b == nil || b.RenewalData == nil {
		return 0
	}
	return b.RenewalData[instanceID].ExpirationTs
}

func (s *BillingServiceServer) executePostRefundActions(ctx context.Context, log *zap.Logger, inv *graph.Invoice) (*graph.Invoice, error) {

	// Reverting invoice transactions
	transactions := make([]string, 0)
	if inv.Transactions == nil {
		inv.Transactions = make([]string, 0)
	}
	for _, trId := range inv.GetTransactions() {
		tr, err := s.transactions.Get(ctx, trId)
		if err != nil {
			log.Error("Failed to get transaction", zap.Error(err))
			return nil, fmt.Errorf("failed to get transaction: %w", err)
		}
		if tr, err = s.applyTransaction(ctx, -tr.GetTotal(), tr.GetAccount(), tr.GetCurrency(), false, metaForInvoiceRefund(inv)); err != nil {
			log.Error("Failed to apply transaction", zap.Error(err))
			return nil, fmt.Errorf("failed to apply transaction: %w", err)
		}
		if tr != nil {
			transactions = append(transactions, tr.GetUuid())
		}
	}
	inv.Transactions = append(inv.Transactions, transactions...)

	switch inv.GetType() {
	case pb.ActionType_INSTANCE_START:
		for _, i := range inv.GetInstances() {
			if i == "" {
				continue
			}
			if err := s.rewindGrantedStartPeriod(ctx, log, i); err != nil {
				return inv, err
			}
		}
		_z := 0
		errs := &_z
		m := &sync.Mutex{}
		g := &errgroup.Group{}
		for _, i := range inv.GetInstances() {
			id := i
			g.Go(func() error {
				if err := s.instanceCommandsPub(&epb.Event{
					Uuid: id,
					Key:  services_registry.CommandInstanceInvoke,
					Type: "suspend",
				}); err != nil {
					m.Lock()
					*errs = *errs + 1
					m.Unlock()
					return err
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			if *errs == len(inv.GetInstances()) {
				return inv, fmt.Errorf("failed to publish suspend command: %w", err)
			}
			log.Error("FATAL: somehow published only some of suspend commands", zap.Error(err), zap.Int("errs", *errs), zap.Int("instances", len(inv.GetInstances())))
			return inv, ps.NoNackErr(fmt.Errorf("failed to publish suspend command for some instances, but not for all: %w", err))
		}

	case pb.ActionType_INSTANCE_RENEWAL:
		_z := 0
		errs := &_z
		m := &sync.Mutex{}
		g := &errgroup.Group{}
		for _, i := range inv.GetInstances() {
			id := i
			g.Go(func() error {
				if err := s.instanceCommandsPub(&epb.Event{
					Uuid: id,
					Key:  services_registry.CommandInstanceInvoke,
					Type: "cancel_renew",
				}); err != nil {
					m.Lock()
					*errs = *errs + 1
					m.Unlock()
					return err
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			if *errs == len(inv.GetInstances()) {
				return inv, fmt.Errorf("failed to publish cancel_renew command: %w", err)
			}
			log.Error("FATAL: somehow published only some of cancel_renew commands", zap.Error(err), zap.Int("errs", *errs), zap.Int("instances", len(inv.GetInstances())))
			return inv, ps.NoNackErr(fmt.Errorf("failed to publish cancel_renew command for some instances, but not for all: %w", err))
		}
	}

	return inv, nil
}

func invoiceHasWhmcsID(meta map[string]*structpb.Value) bool {
	if meta == nil {
		return false
	}
	id, ok := meta["whmcs_invoice_id"]
	if !ok || id == nil {
		return false
	}
	if id.GetNumberValue() > 0 {
		return true
	}
	return id.GetStringValue() != ""
}

func isPendingWhmcsSyncInvoice(inv *pb.Invoice) bool {
	if inv.GetStatus() != pb.BillingStatus_UNPAID {
		return false
	}
	meta := inv.GetMeta()
	if meta == nil || !meta["whmcs_sync_required"].GetBoolValue() {
		return false
	}
	return !invoiceHasWhmcsID(meta)
}

func (s *BillingServiceServer) hasPendingWhmcsSyncInvoice(ctx context.Context, accountID string) (bool, error) {
	invoices, err := s.invoices.List(ctx, accountID, map[string]interface{}{
		"status": pb.BillingStatus_UNPAID,
	})
	if err != nil {
		return false, err
	}
	for _, inv := range invoices {
		if isPendingWhmcsSyncInvoice(inv.Invoice) {
			return true, nil
		}
	}
	return false, nil
}
