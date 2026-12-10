package eventbus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/arangodb/go-driver"
	"github.com/golang-jwt/jwt/v4"
	pb "github.com/slntopp/nocloud-proto/events"
	elpb "github.com/slntopp/nocloud-proto/events_logging"
	"github.com/slntopp/nocloud/pkg/nocloud"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/structpb"
)

type EventHandler func(context.Context, *zap.Logger, *pb.Event, driver.Database) (*pb.Event, error)

var (
	overdueCCHost          string
	overdueSigningKey      []byte
	overdueDepartmentKey   string
	overdueWhmcsSenderUUID string
)

func SetupOverdueTicketHandler(ccHost string, signingKey []byte, departmentKey, whmcsSenderUUID string) {
	overdueCCHost = ccHost
	overdueSigningKey = signingKey
	overdueDepartmentKey = departmentKey
	overdueWhmcsSenderUUID = strings.TrimSpace(whmcsSenderUUID)
}

var handlers = map[string]EventHandler{
	"instance_suspended":          GetInstAccountHandler,
	"instance_unsuspended":        GetInstAccountHandler,
	"instance_created":            GetInstAccountHandler,
	"instance_deleted":            GetInstAccountHandler,
	"expiry_notification":         GetInstAccountHandler,
	"suspend_expiry_notification": GetInstAccountHandler,
	"suspend_delete_instance":     GetInstAccountHandler,
	"instance_renew":              GetInstAccountHandler,
	"pending_notification":        GetInstAccountHandler,
	"instance_credentials":        GetInstAccountHandler,
	"inactive_chat_closed":        nil,
	"logging":                     EventLoggingHandler,
	"invoice_published":           nil,
	"invoice_paid":                nil,
	"overdue_ticket":              OverdueTicketHandler,
	"renew_failed_ticket":         OverdueTicketHandler,
	"drive_mismatch_ticket":       OverdueTicketHandler,
	"ip_pool_exhausted":           OverdueTicketHandler,
	"domain_taken":                OverdueTicketHandler,
}

var getInstanceAccount = `
LET doc = DOCUMENT(@inst)

LET srv = LAST(
FOR node, edge, path IN 2
    INBOUND doc
    GRAPH @permissions
    FILTER path.edges[*].role == ["owner","owner"]
    FILTER IS_SAME_COLLECTION(node, @@services)
        RETURN node
    )

LET account = LAST(
    FOR node, edge, path IN 2
    INBOUND srv
    GRAPH @permissions
    FILTER path.edges[*].role == ["owner","owner"]
    FILTER IS_SAME_COLLECTION(node, @@accounts)
        RETURN node
    )

LET rate_one = LAST(
	FOR i IN @@c2c
    FILTER (i.to.id == 0 || i.from.id == 0) && i.rate == 1
        RETURN i
)

LET default_cur = rate_one.to.id == 0 ? rate_one.from : rate_one.to

LET currency = account.currency != null ? account.currency : default_cur
LET rate = PRODUCT(
	FOR vertex, edge IN OUTBOUND
	SHORTEST_PATH DOCUMENT(CONCAT(@currencies, "/", default_cur.id))
	TO DOCUMENT(CONCAT(@currencies, "/", currency.id))
	GRAPH @graph
	FILTER edge
		RETURN edge.rate
)

	LET product_conf = doc.billing_plan.products[doc.product]
	LET price = product_conf == null ? 0 : product_conf.price

LET total = @inner_price == 0 ? price : @inner_price

RETURN {
	account: account._key, 
	account_title: account.title,
	service: srv.title, 
	instance: doc.title, 
	product: doc.product,
	plan_uuid: doc.billing_plan == null ? "" : doc.billing_plan.uuid,
	plan_title: doc.billing_plan == null ? "" : doc.billing_plan.title,
	period: product_conf == null ? 0 : product_conf.period,
	next_payment_date: doc.data.next_payment_date,
	due: doc.data.next_payment_date != null && doc.data.next_payment_date != 0
		? doc.data.next_payment_date
		: (doc.data.expiration != null && doc.data.expiration != 0
			? doc.data.expiration
			: doc.data.last_monitoring),
	ips: doc.state.meta.networking.public,
	price: total * rate
}
`

type EventInfo struct {
	Account         string  `json:"account"`
	AccountTitle    string  `json:"account_title"`
	Service         string  `json:"service"`
	Instance        string  `json:"instance"`
	Product         string  `json:"product,omitempty"`
	PlanUUID        string  `json:"plan_uuid,omitempty"`
	PlanTitle       string  `json:"plan_title,omitempty"`
	Ips             []any   `json:"ips,omitempty"`
	NextPaymentDate float64 `json:"next_payment_date,omitempty"`
	Period          float64 `json:"period,omitempty"`
	Due             float64 `json:"due,omitempty"`
	Price           float64 `json:"price,omitempty"`
}

func GetInstAccountHandler(ctx context.Context, _ *zap.Logger, event *pb.Event, db driver.Database) (*pb.Event, error) {
	if event.GetData() == nil {
		event.Data = make(map[string]*structpb.Value)
	}

	var innerPrice float64
	price, ok := event.GetData()["price"]
	if ok {
		innerPrice = price.GetNumberValue()
	}

	inst := driver.NewDocumentID(schema.INSTANCES_COL, event.GetUuid())

	cursor, err := db.Query(ctx, getInstanceAccount, map[string]interface{}{
		"inst":        inst,
		"permissions": schema.PERMISSIONS_GRAPH.Name,
		"@services":   schema.SERVICES_COL,
		"@accounts":   schema.ACCOUNTS_COL,
		"currencies":  schema.CUR_COL,
		"graph":       schema.BILLING_GRAPH.Name,
		"@c2c":        schema.CUR2CUR,
		"inner_price": innerPrice,
	})
	if err != nil {
		return nil, err
	}

	defer cursor.Close()

	var eventInfo EventInfo
	for cursor.HasMore() {
		_, err := cursor.ReadDocument(ctx, &eventInfo)
		if err != nil {
			return nil, err
		}
	}

	event.Data["service"] = structpb.NewStringValue(eventInfo.Service)
	event.Data["instance"] = structpb.NewStringValue(eventInfo.Instance)
	if eventInfo.Product != "" {
		event.Data["product"] = structpb.NewStringValue(eventInfo.Product)
	}
	if eventInfo.Ips != nil {
		listValue, _ := structpb.NewList(eventInfo.Ips)
		event.Data["ips"] = structpb.NewListValue(listValue)
	}
	if eventInfo.NextPaymentDate != 0 {
		event.Data["next_payment_date"] = structpb.NewNumberValue(eventInfo.NextPaymentDate)
	}
	event.Data["instance_uuid"] = structpb.NewStringValue(event.GetUuid())
	event.Data["price"] = structpb.NewNumberValue(eventInfo.Price)
	event.Uuid = eventInfo.Account
	event.Type = "email"

	return event, nil
}

func overdueServiceToken() (string, error) {
	return overdueCCJWT(schema.ROOT_ACCOUNT_KEY)
}

func overdueCCJWT(account string) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		nocloud.NOCLOUD_ACCOUNT_CLAIM:   account,
		nocloud.NOCLOUD_INSTANCE_CLAIM:  "placeholder",
		nocloud.NOCLOUD_ROOT_CLAIM:      4,
		nocloud.NOCLOUD_NOSESSION_CLAIM: true,
	}).SignedString(overdueSigningKey)
}

func overdueCCPost(ctx context.Context, path string, payload any, token string) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal body: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, overdueCCHost+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

type overdueCCDepartmentInfo struct {
	Admins  []string
	WhmcsID string
}

func overdueCCDepartmentInfoFetch(ctx context.Context, token, departmentKey string) (*overdueCCDepartmentInfo, error) {
	defaults, err := overdueCCFetchDefaults(ctx, token)
	if err != nil {
		return nil, err
	}
	return defaults.departmentInfo(departmentKey)
}

func overdueAppendUniqueAdminUUID(admins []string, uuid string) []string {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return admins
	}
	if slices.Contains(admins, uuid) {
		return admins
	}
	return append(slices.Clone(admins), uuid)
}

func stripOverdueBillingDecor(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "&monthly", "")
	s = strings.ReplaceAll(s, "&Monthly", "")
	return strings.TrimSpace(s)
}

func parseChatUUIDFromCreate(respBody []byte) (string, error) {
	var chat struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(respBody, &chat); err != nil {
		return "", err
	}
	if chat.UUID == "" {
		return "", fmt.Errorf("empty chat uuid in create response")
	}
	return chat.UUID, nil
}

func supportTicketCopy(event *pb.Event, info EventInfo) (topic, content string) {
	switch event.GetKey() {
	case "ip_pool_exhausted":
		return formatIPPoolTicketTopic(info), formatIPPoolTicketMessage(info, event)
	case "domain_taken":
		return formatDomainTakenTopic(info, event), formatDomainTakenMessage(info, event)
	default:
		return formatOverdueTicketTopic(info), formatOverdueTicketMessage(info)
	}
}

func formatIPPoolTicketTopic(info EventInfo) string {
	name := stripOverdueBillingDecor(info.Instance)
	if name == "" {
		name = stripOverdueBillingDecor(info.Product)
	}
	if name == "" {
		name = info.AccountTitle
	}
	return fmt.Sprintf("Нет свободных IP: %s", name)
}

func formatIPPoolTicketMessage(info EventInfo, event *pb.Event) string {
	clientName := info.AccountTitle
	if clientName == "" {
		clientName = info.Account
	}
	errMsg := ""
	if event != nil {
		if data := event.GetData(); data != nil {
			if v := data["error"]; v != nil {
				errMsg = v.GetStringValue()
			}
		}
	}
	if errMsg == "" {
		errMsg = "ip pool exhausted"
	}
	return fmt.Sprintf(`Здравствуйте.

Услуга "%s" (клиент %s) не создана: в пуле закончились свободные IP-адреса.
Ошибка: %s

После пополнения пула создание возобновится автоматически.

С уважением, служба поддержки.`,
		formatOverdueServiceDetails(info), clientName, errMsg)
}

func formatOverdueTicketTopic(info EventInfo) string {
	name := stripOverdueBillingDecor(info.Instance)
	if name == "" {
		name = stripOverdueBillingDecor(info.Product)
	}
	return fmt.Sprintf("Уведомление об удалении услуги: %s", name)
}

func formatOverdueServiceDetails(info EventInfo) string {
	var parts []string
	if inst := stripOverdueBillingDecor(info.Instance); inst != "" {
		parts = append(parts, fmt.Sprintf("название: %s", inst))
	}
	if prod := stripOverdueBillingDecor(info.Product); prod != "" {
		parts = append(parts, fmt.Sprintf("тариф: %s", prod))
	}
	if ips := formatOverdueIPs(info.Ips); ips != "" {
		parts = append(parts, fmt.Sprintf("IP: %s", ips))
	}
	if len(parts) == 0 {
		return "не указано"
	}
	return strings.Join(parts, ", ")
}

func formatOverdueIPs(ips []any) string {
	var out []string
	for _, ip := range ips {
		switch v := ip.(type) {
		case string:
			if v != "" {
				out = append(out, v)
			}
		}
	}
	return strings.Join(out, ", ")
}

func formatOverdueTicketMessage(info EventInfo) string {
	clientName := info.AccountTitle
	if clientName == "" {
		clientName = info.Account
	}
	return fmt.Sprintf(`Здравствуйте.

Уважаемый %s, сообщаем, что оказание услуги: "%s" приостановлено в связи с истечением срока оплаты.

Информация о выставленных счетах доступна в личном кабинете.
Обращаем внимание, что в случае неоплаты счета, размещенные данные будут удалены без возможности восстановления.
Если Вам нужна помощь, пожалуйста, свяжитесь с нами.

С уважением, служба поддержки.`,
		clientName, formatOverdueServiceDetails(info))
}

func formatRenewFailedTicketTopic(info EventInfo) string {
	name := stripOverdueBillingDecor(info.Instance)
	if name == "" {
		name = stripOverdueBillingDecor(info.Product)
	}
	return fmt.Sprintf("Ошибка продления домена: %s", name)
}

func formatRenewFailedTicketMessage(info EventInfo, action, errText string) string {
	clientName := info.AccountTitle
	if clientName == "" {
		clientName = info.Account
	}
	if action == "" {
		action = "free_renew"
	}
	if errText == "" {
		errText = "неизвестная ошибка регистратора"
	}
	return fmt.Sprintf(`Здравствуйте.

Уважаемый %s, сообщаем, что что-то пошло не так при продлении услуги: "%s".

Событие: продление домена (%s)
Ошибка: %s

Счёт уже оплачен, но регистратор не продлил домен. Служба поддержки уведомлена, повторные попытки продолжаются автоматически.

С уважением, служба поддержки.`,
		clientName, formatOverdueServiceDetails(info), action, errText)
}

func formatDomainTakenTopic(info EventInfo, event *pb.Event) string {
	domain := domainTakenName(info, event)
	if domainTakenConflict(event) {
		return fmt.Sprintf("Домен занят: %s", domain)
	}
	return fmt.Sprintf("Не создана панель: %s", domain)
}

func formatDomainTakenMessage(info EventInfo, event *pb.Event) string {
	domain := domainTakenName(info, event)
	clientName := info.AccountTitle
	if clientName == "" {
		clientName = info.Account
	}
	data := event.GetData()
	lines := []string{
		"Здравствуйте.",
		"",
		fmt.Sprintf("Заказ хостинга принят. Панель для домена %s не создана.", domain),
		"",
	}
	if errText := strings.TrimSpace(data["error"].GetStringValue()); errText != "" {
		lines = append(lines, fmt.Sprintf("Ошибка cPanel: %s", errText))
	}
	lines = append(lines,
		"",
		fmt.Sprintf("Новая услуга: %s", formatOverdueServiceDetails(info)),
		fmt.Sprintf("Новый инстанс: %s", event.GetUuid()),
		fmt.Sprintf("Клиент: %s", clientName),
		"",
		"Нужно проверить, кому принадлежит домен, и решить, что делать с заказом.",
		"",
		"С уважением, служба поддержки.",
	)
	return strings.Join(lines, "\n")
}

// formatDomainOwnerNote is the internal comment. The customer never sees it:
// it is sent as an admin-only chat note and as a WHMCS ticket note.
func formatDomainOwnerNote(domain string, holder domainHolder) string {
	if holder.Account == "" && holder.UUID == "" && holder.Email == "" {
		return ""
	}
	who := strings.TrimSpace(holder.Title)
	if who == "" {
		who = holder.Account
	}
	lines := []string{
		fmt.Sprintf("Домен %s уже занят.", domain),
	}
	if who != "" || holder.Account != "" {
		lines = append(lines, fmt.Sprintf("Клиент: %s (%s)", who, holder.Account))
	}
	if holder.Email != "" {
		lines = append(lines, "Почта: "+holder.Email)
	}
	service := strings.TrimSpace(holder.Service)
	if service == "" {
		service = strings.TrimSpace(holder.Instance)
	}
	if service != "" || holder.UUID != "" {
		lines = append(lines, fmt.Sprintf("Услуга: %s (%s)", service, holder.UUID))
	}
	return strings.Join(lines, "\n")
}

type domainHolder struct {
	Account  string `json:"account"`
	Title    string `json:"title"`
	Email    string `json:"email"`
	Instance string `json:"instance"`
	Service  string `json:"service"`
	UUID     string `json:"uuid"`
}

func domainOwnerNote(ctx context.Context, db driver.Database, event *pb.Event) string {
	id := strings.TrimSpace(event.GetData()["existing_instance"].GetStringValue())
	if id == "" {
		return ""
	}
	holder := domainHolder{
		UUID:     id,
		Instance: event.GetData()["existing_title"].GetStringValue(),
	}
	if looked, err := lookupDomainHolder(ctx, db, id); err == nil && looked != nil {
		if looked.UUID == "" {
			looked.UUID = id
		}
		if looked.Instance == "" {
			looked.Instance = holder.Instance
		}
		holder = *looked
	}
	return formatDomainOwnerNote(domainTakenName(EventInfo{}, event), holder)
}

func lookupDomainHolder(ctx context.Context, db driver.Database, instanceUUID string) (*domainHolder, error) {
	cursor, err := db.Query(ctx, `
LET doc = DOCUMENT(@inst)
LET srv = LAST(
  FOR node, edge, path IN 2 INBOUND doc
    GRAPH @permissions
    FILTER path.edges[*].role == ["owner","owner"]
    FILTER IS_SAME_COLLECTION(node, @@services)
    RETURN node
)
LET account = LAST(
  FOR node, edge, path IN 2 INBOUND srv
    GRAPH @permissions
    FILTER path.edges[*].role == ["owner","owner"]
    FILTER IS_SAME_COLLECTION(node, @@accounts)
    RETURN node
)
RETURN {
  account: account._key,
  title: account.title,
  email: account.data.email,
  instance: doc.title,
  service: srv.title,
  uuid: doc._key
}
`, map[string]interface{}{
		"inst":        driver.NewDocumentID(schema.INSTANCES_COL, instanceUUID),
		"permissions": schema.PERMISSIONS_GRAPH.Name,
		"@services":   schema.SERVICES_COL,
		"@accounts":   schema.ACCOUNTS_COL,
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	if !cursor.HasMore() {
		return nil, nil
	}
	var holder domainHolder
	if _, err := cursor.ReadDocument(ctx, &holder); err != nil {
		return nil, err
	}
	return &holder, nil
}

func domainTakenName(info EventInfo, event *pb.Event) string {
	if domain := strings.TrimSpace(event.GetData()["domain"].GetStringValue()); domain != "" {
		return domain
	}
	if name := stripOverdueBillingDecor(info.Instance); name != "" {
		return name
	}
	return event.GetUuid()
}

func domainTakenConflict(event *pb.Event) bool {
	if event.GetData()["existing_instance"].GetStringValue() != "" {
		return true
	}
	text := strings.ToLower(event.GetData()["error"].GetStringValue())
	return strings.Contains(text, "already") ||
		strings.Contains(text, "dns entry") ||
		strings.Contains(text, "taken") ||
		strings.Contains(text, "занят")
}

func formatDriveMismatchTicketTopic(info EventInfo, instanceUUID string) string {
	name := stripOverdueBillingDecor(info.Instance)
	if name == "" {
		name = instanceUUID
	}
	return fmt.Sprintf("Рассинхрон диска: %s", name)
}

func formatDriveMismatchTicketMessage(info EventInfo, instanceUUID string, d map[string]*structpb.Value) string {
	return fmt.Sprintf("Рассинхрон диска: NoCloud %.0f GB, OpenNebula %.0f GB.\nИнстанс: %s (%s)\nVMID: %.0f\nКлиенту начисляется возврат за диск. Проверьте размеры.",
		d["nocloud_gb"].GetNumberValue(), d["one_gb"].GetNumberValue(),
		info.Instance, instanceUUID, d["vmid"].GetNumberValue())
}

func OverdueTicketHandler(ctx context.Context, log *zap.Logger, event *pb.Event, db driver.Database) (*pb.Event, error) {
	if overdueCCHost == "" {
		log.Warn("CC_HOST not set, skipping overdue ticket creation")
		event.Type = "noop"
		return event, nil
	}

	inst := driver.NewDocumentID(schema.INSTANCES_COL, event.GetUuid())
	cursor, err := db.Query(ctx, getInstanceAccount, map[string]interface{}{
		"inst":        inst,
		"permissions": schema.PERMISSIONS_GRAPH.Name,
		"@services":   schema.SERVICES_COL,
		"@accounts":   schema.ACCOUNTS_COL,
		"currencies":  schema.CUR_COL,
		"graph":       schema.BILLING_GRAPH.Name,
		"@c2c":        schema.CUR2CUR,
		"inner_price": 0,
	})
	if err != nil {
		return nil, fmt.Errorf("overdue ticket: query account: %w", err)
	}
	defer cursor.Close()

	var info EventInfo
	for cursor.HasMore() {
		if _, err := cursor.ReadDocument(ctx, &info); err != nil {
			return nil, fmt.Errorf("overdue ticket: read account: %w", err)
		}
	}

	if info.Account == "" {
		log.Warn("overdue ticket: account not found", zap.String("instance", event.GetUuid()))
		event.Type = "noop"
		return event, nil
	}

	token, err := overdueServiceToken()
	if err != nil {
		return nil, fmt.Errorf("overdue ticket: sign token: %w", err)
	}

	defaults, err := overdueCCFetchDefaults(ctx, token)
	if err != nil {
		log.Warn("overdue ticket: failed to load chat settings, using env/hardcoded defaults", zap.Error(err))
	}

	var (
		topic, message string
		ticketConf     overdueAutoTicketConf
	)

	switch event.GetKey() {
	case "renew_failed_ticket":
		data := event.GetData()
		topic = formatRenewFailedTicketTopic(info)
		message = formatRenewFailedTicketMessage(info, data["action"].GetStringValue(), data["error"].GetStringValue())
		ticketConf = overdueAutoTicketConf{
			Enabled:    true,
			Department: overdueDepartmentKey,
			SenderUUID: overdueWhmcsSenderUUID,
		}

	case "drive_mismatch_ticket":
		topic = formatDriveMismatchTicketTopic(info, event.GetUuid())
		message = formatDriveMismatchTicketMessage(info, event.GetUuid(), event.GetData())
		ticketConf = overdueAutoTicketConf{
			Enabled:    true,
			Department: overdueDepartmentKey,
			SenderUUID: overdueWhmcsSenderUUID,
		}

	case "domain_taken":
		var botValues map[string]string
		if defaults != nil && defaults.Bot != nil {
			botValues = defaults.Bot.Values
		}
		profile := resolveTicketProfile(event.GetKey(), botValues)
		if !profile.Enabled {
			log.Info("domain ticket: disabled in chat settings, skipping", zap.String("instance", event.GetUuid()))
			event.Type = "noop"
			return event, nil
		}
		topic, message = ticketText(event, info, profile)
		ticketConf = overdueAutoTicketConf{
			Enabled:     true,
			Department:  profile.Department,
			Admins:      profile.Admins,
			Responsible: profile.Responsible,
			SenderUUID:  profile.SenderUUID,
		}

	case "ip_pool_exhausted":
		var botValues map[string]string
		if defaults != nil && defaults.Bot != nil {
			botValues = defaults.Bot.Values
		}
		profile := resolveTicketProfile(event.GetKey(), botValues)
		if !profile.Enabled {
			log.Info("ip pool ticket: disabled in chat settings, skipping", zap.String("instance", event.GetUuid()))
			event.Type = "noop"
			return event, nil
		}
		topic, message = ticketText(event, info, profile)
		ticketConf = overdueAutoTicketConf{
			Enabled:     true,
			Department:  profile.Department,
			Admins:      profile.Admins,
			Responsible: profile.Responsible,
			SenderUUID:  profile.SenderUUID,
		}

	default: // overdue_ticket
		ticketConf = overdueAutoTicketConf{
			Enabled:    true,
			Department: overdueDepartmentKey,
			SenderUUID: overdueWhmcsSenderUUID,
		}
		if defaults != nil {
			fromUI := defaults.autoTicketConf()
			ticketConf.Enabled = fromUI.Enabled
			if fromUI.Department != "" {
				ticketConf.Department = fromUI.Department
			}
			if fromUI.SenderUUID != "" {
				ticketConf.SenderUUID = fromUI.SenderUUID
			}
			ticketConf.Admins = fromUI.Admins
			ticketConf.Responsible = fromUI.Responsible
			ticketConf.Topic = fromUI.Topic
			ticketConf.Message = fromUI.Message
			ticketConf.DefaultDelayHours = fromUI.DefaultDelayHours
			ticketConf.Delays = fromUI.Delays
			ticketConf.ExcludedPlans = fromUI.ExcludedPlans
		}
		if !ticketConf.Enabled {
			log.Info("overdue ticket: disabled in chat settings, skipping")
			event.Type = "noop"
			return event, nil
		}
		if ticketConf.isPlanExcluded(info.PlanUUID) {
			log.Info("overdue ticket: skipped, price model is excluded",
				zap.String("instance", event.GetUuid()),
				zap.String("plan_uuid", info.PlanUUID),
				zap.String("plan_title", info.PlanTitle))
			event.Type = "noop"
			return event, nil
		}
		if _, period := resolveOverdueDueAndPeriod(event.GetData(), info); period == 0 {
			log.Info("overdue ticket: skipped, product has no billing period (one-time)",
				zap.String("instance", event.GetUuid()))
			event.Type = "noop"
			return event, nil
		}
		if skipOverdueTicketUntilDelay(log, ticketConf, event.GetData(), info) {
			event.Type = "noop"
			return event, nil
		}
		topic, message = resolveOverdueTicketTexts(ticketConf, info)
	}

	createPayload := map[string]any{
		"owner":  info.Account,
		"users":  []string{info.Account},
		"topic":  topic,
		"status": 0,
	}
	if ticketConf.Responsible != "" {
		createPayload["responsible"] = ticketConf.Responsible
	}

	var deptWhmcsID string
	departmentKey := ticketConf.Department
	senderUUID := ticketConf.SenderUUID
	if departmentKey != "" {
		createPayload["department"] = departmentKey
		var (
			deptInfo *overdueCCDepartmentInfo
			deptErr  error
		)
		if defaults != nil {
			deptInfo, deptErr = defaults.departmentInfo(departmentKey)
		} else {
			deptErr = fmt.Errorf("chat settings not loaded")
		}
		if deptErr != nil {
			log.Warn("overdue ticket: department config not loaded", zap.Error(deptErr))
		} else {
			admins := deptInfo.Admins
			deptWhmcsID = deptInfo.WhmcsID
			for _, extra := range ticketConf.Admins {
				admins = overdueAppendUniqueAdminUUID(admins, extra)
			}
			if senderUUID != "" {
				admins = overdueAppendUniqueAdminUUID(admins, senderUUID)
			}
			if len(admins) == 0 {
				log.Warn("overdue ticket: department has no admins", zap.String("department", departmentKey))
			} else {
				createPayload["admins"] = admins
				log.Debug("overdue ticket: assigned department admins",
					zap.String("department", departmentKey),
					zap.Int("admins", len(admins)))
			}
			if deptWhmcsID != "" {
				createPayload["meta"] = map[string]any{
					"data": map[string]any{
						"dept_id": deptWhmcsID,
					},
				}
			} else {
				log.Warn("overdue ticket: CC department has no whmcsId; WHMCS OpenTicket may fail",
					zap.String("department", departmentKey))
			}
		}
	} else {
		admins := slices.Clone(ticketConf.Admins)
		if senderUUID != "" {
			admins = overdueAppendUniqueAdminUUID(admins, senderUUID)
		}
		if len(admins) > 0 {
			createPayload["admins"] = admins
		}
		if senderUUID != "" {
			log.Warn("overdue ticket: sender is set but department is empty; need department for WHMCS dept_id")
		}
	}

	if departmentKey != "" && deptWhmcsID != "" && senderUUID == "" {
		log.Warn("overdue ticket: set sender UUID in Chat settings (staff NoCloud UUID with whmcs_admin_id) so the first message opens WHMCS as admin")
	}

	// ChatsAPI/Create sets chat owner from JWT (not from payload). Root → owner "0" (nocloud);
	// WHMCS OpenTicket treats the first message as admin opener only if sender ∈ chat.admins.
	// Use the same staff JWT for Create+Send when configured so CC owner matches the opener.
	createToken := token
	sendToken := token
	if senderUUID != "" {
		staffTok, err := overdueCCJWT(senderUUID)
		if err != nil {
			return nil, fmt.Errorf("overdue ticket: sign staff token: %w", err)
		}
		createToken = staffTok
		sendToken = staffTok
	}

	createStatus, createBody, err := overdueCCPost(ctx, "/cc.ChatsAPI/Create", createPayload, createToken)
	if err != nil {
		return nil, fmt.Errorf("overdue ticket: create chat: %w", err)
	}
	if createStatus >= 300 {
		log.Error("overdue ticket: create chat failed",
			zap.Int("status", createStatus),
			zap.String("body", string(createBody)))
		event.Type = "noop"
		return event, nil
	}

	if event.GetKey() == "overdue_ticket" {
		if err := markOverdueTicketCreated(ctx, db, event.GetUuid()); err != nil {
			log.Warn("overdue ticket: failed to persist created flag", zap.Error(err), zap.String("instance", event.GetUuid()))
		}
	}

	chatUUID, err := parseChatUUIDFromCreate(createBody)
	if err != nil {
		log.Error("overdue ticket: parse chat uuid", zap.Error(err), zap.String("body", string(createBody)))
		event.Type = "noop"
		return event, nil
	}

	sendStatus, sendBody, err := overdueCCPost(ctx, "/cc.MessagesAPI/Send", map[string]any{
		"chat":    chatUUID,
		"content": message,
		"kind":    0,
	}, sendToken)
	if err != nil {
		return nil, fmt.Errorf("overdue ticket: send message: %w", err)
	}
	if sendStatus >= 300 {
		log.Error("overdue ticket: send message failed",
			zap.Int("status", sendStatus),
			zap.String("chat", chatUUID),
			zap.String("body", string(sendBody)))
	} else if event.GetKey() == "domain_taken" {
		if note := domainOwnerNote(ctx, db, event); note != "" {
			noteStatus, noteBody, noteErr := overdueCCPost(ctx, "/cc.MessagesAPI/Send", map[string]any{
				"chat":    chatUUID,
				"content": note,
				"kind":    1,
			}, sendToken)
			if noteErr != nil {
				log.Warn("domain ticket: internal note", zap.Error(noteErr), zap.String("chat", chatUUID))
			} else if noteStatus >= 300 {
				log.Warn("domain ticket: internal note rejected",
					zap.Int("status", noteStatus),
					zap.String("chat", chatUUID),
					zap.String("body", string(noteBody)))
			}
		}
		log.Info("overdue ticket created with message",
			zap.String("account", info.Account),
			zap.String("instance", event.GetUuid()),
			zap.String("chat", chatUUID))
	} else {
		log.Info("overdue ticket created with message",
			zap.String("account", info.Account),
			zap.String("instance", event.GetUuid()),
			zap.String("chat", chatUUID))
	}

	event.Type = "noop"
	return event, nil
}

func EventLoggingHandler(_ context.Context, log *zap.Logger, event *pb.Event, _ driver.Database) (*pb.Event, error) {
	data := event.GetData()
	scope := data["scope"].GetStringValue()
	action := data["action"].GetStringValue()
	diff := data["diff"].GetStringValue()
	if scope == "" || action == "" {
		log.Warn("Invalid event for logging. Scope or action missing. skip logging", zap.Any("event", event))
		return event, nil
	}

	logEvent := &elpb.Event{
		Scope:     scope,
		Action:    action,
		Rc:        0,
		Requestor: schema.ROOT_ACCOUNT_KEY,
		Ts:        time.Now().Unix(),
		Snapshot: &elpb.Snapshot{
			Diff: diff,
		},
		Priority: event.Priority,
		Entity:   event.Type,
		Uuid:     event.Uuid,
	}

	nocloud.Log(log, logEvent)
	log.Debug("Logged event", zap.Any("event", logEvent))

	event.Type = "log"
	event.Uuid = scope
	return event, nil
}
