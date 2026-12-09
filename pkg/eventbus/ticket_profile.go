package eventbus

import (
	"strings"

	pb "github.com/slntopp/nocloud-proto/events"
)

const (
	autoTicketPrefix        = "auto_ticket"
	ipPoolTicketPrefix      = "ip_pool_ticket"
	domainTakenTicketPrefix = "domain_taken_ticket"
)

type ccTicketProfile struct {
	Enabled     bool
	Department  string
	Admins      []string
	Responsible string
	SenderUUID  string
	Topic       string
	Message     string
}

func parseCCTicketProfile(values map[string]string, prefix string) ccTicketProfile {
	if values == nil {
		values = map[string]string{}
	}
	rawEnabled := strings.ToLower(strings.TrimSpace(values[prefix+".enabled"]))
	enabled := rawEnabled == "" || (rawEnabled != "false" && rawEnabled != "0" && rawEnabled != "no")
	return ccTicketProfile{
		Enabled:     enabled,
		Department:  strings.TrimSpace(values[prefix+".department"]),
		Admins:      splitCSV(values[prefix+".admins"]),
		Responsible: strings.TrimSpace(values[prefix+".responsible"]),
		SenderUUID:  strings.TrimSpace(values[prefix+".sender_uuid"]),
		Topic:       values[prefix+".topic"],
		Message:     values[prefix+".message"],
	}
}

func resolveTicketProfile(eventKey string, values map[string]string) ccTicketProfile {
	overdue := parseCCTicketProfile(values, autoTicketPrefix)
	if overdue.Department == "" {
		overdue.Department = overdueDepartmentKey
	}
	if overdue.SenderUUID == "" {
		overdue.SenderUUID = overdueWhmcsSenderUUID
	}

	var prefix string
	switch eventKey {
	case "ip_pool_exhausted":
		prefix = ipPoolTicketPrefix
	case "domain_taken":
		prefix = domainTakenTicketPrefix
	default:
		return overdue
	}

	specific := parseCCTicketProfile(values, prefix)
	if specific.Department == "" {
		specific.Department = firstNonEmpty(overdue.Department, overdueDepartmentKey)
	}
	if specific.SenderUUID == "" {
		specific.SenderUUID = firstNonEmpty(overdue.SenderUUID, overdueWhmcsSenderUUID)
	}
	if specific.Responsible == "" {
		specific.Responsible = overdue.Responsible
	}
	if len(specific.Admins) == 0 {
		specific.Admins = overdue.Admins
	}
	return specific
}

func ticketText(event *pb.Event, info EventInfo, profile ccTicketProfile) (topic, content string) {
	fallbackTopic, fallbackMessage := supportTicketCopy(event, info)
	topic = strings.TrimSpace(profile.Topic)
	if topic == "" {
		topic = fallbackTopic
	} else {
		topic = applyTicketPlaceholders(topic, info, event)
	}
	content = strings.TrimSpace(profile.Message)
	if content == "" {
		content = fallbackMessage
	} else {
		content = applyTicketPlaceholders(content, info, event)
	}
	return topic, content
}

func applyTicketPlaceholders(s string, info EventInfo, event *pb.Event) string {
	clientName := info.AccountTitle
	if clientName == "" {
		clientName = info.Account
	}
	errMsg := eventError(event)
	if errMsg == "" && event.GetKey() == "ip_pool_exhausted" {
		errMsg = "ip pool exhausted"
	}
	replacer := strings.NewReplacer(
		"{CLIENT_NAME}", clientName,
		"{INSTANCE}", stripOverdueBillingDecor(info.Instance),
		"{INSTANCE_UUID}", event.GetUuid(),
		"{PRODUCT}", stripOverdueBillingDecor(info.Product),
		"{IPS}", formatOverdueIPs(info.Ips),
		"{SERVICE_DETAILS}", formatOverdueServiceDetails(info),
		"{SERVICE}", info.Service,
		"{ERROR}", errMsg,
		"{ACCOUNT}", info.Account,
		"{DOMAIN}", eventDataString(event, "domain"),
		"{EXISTING_INSTANCE}", eventDataString(event, "existing_instance"),
		"{EXISTING_TITLE}", eventDataString(event, "existing_title"),
	)
	return replacer.Replace(s)
}

func eventDataString(event *pb.Event, key string) string {
	if event == nil || event.GetData() == nil {
		return ""
	}
	return event.GetData()[key].GetStringValue()
}

func eventError(event *pb.Event) string {
	if event == nil {
		return ""
	}
	data := event.GetData()
	if data == nil {
		return ""
	}
	if v := data["error"]; v != nil {
		return v.GetStringValue()
	}
	return ""
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
