package eventbus

import (
	"strings"
	"testing"

	pb "github.com/slntopp/nocloud-proto/events"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestFormatDomainTakenMessage(t *testing.T) {
	info := EventInfo{AccountTitle: "Геннадий Фролов", Instance: "Landing", Product: "Landing"}
	event := &pb.Event{
		Uuid: "58fb0e7a",
		Key:  "domain_taken",
		Data: map[string]*structpb.Value{
			"domain":            structpb.NewStringValue("marfi.by"),
			"existing_instance": structpb.NewStringValue("9b6e2f0b"),
			"existing_title":    structpb.NewStringValue("Host S marfi.by"),
		},
	}

	topic := formatDomainTakenTopic(info, event)
	if topic != "Домен занят: marfi.by" {
		t.Fatalf("topic = %q", topic)
	}
	message := formatDomainTakenMessage(info, event)
	for _, part := range []string{
		"Заказ хостинга принят",
		"marfi.by",
		"58fb0e7a",
		"Геннадий Фролов",
	} {
		if !strings.Contains(message, part) {
			t.Fatalf("message missing %q:\n%s", part, message)
		}
	}
	if strings.Contains(message, "9b6e2f0b") || strings.Contains(message, "Host S") {
		t.Fatalf("customer message names the current owner:\n%s", message)
	}
}

func TestFormatDomainOwnerNote(t *testing.T) {
	note := formatDomainOwnerNote("marfi.by", domainHolder{
		Account: "b4903aaf",
		Title:   "Александр Смолиговец",
		Email:   "minsk_marfi@mail.ru",
		Service: "Host S marfi.by",
		UUID:    "9b6e2f0b",
	})
	for _, part := range []string{"marfi.by", "Александр Смолиговец", "b4903aaf", "minsk_marfi@mail.ru", "9b6e2f0b"} {
		if !strings.Contains(note, part) {
			t.Fatalf("note missing %q:\n%s", part, note)
		}
	}
}

func TestResolveDomainTakenProfile(t *testing.T) {
	values := map[string]string{
		"auto_ticket.department":      "support",
		"auto_ticket.sender_uuid":     "staff-1",
		"domain_taken_ticket.topic":   "Домен занят: {DOMAIN}",
		"domain_taken_ticket.enabled": "false",
	}
	profile := resolveTicketProfile("domain_taken", values)
	if profile.Enabled {
		t.Fatal("domain ticket must follow its own switch")
	}
	if profile.Department != "support" || profile.SenderUUID != "staff-1" {
		t.Fatalf("profile = %+v", profile)
	}
	if profile.Topic != "Домен занят: {DOMAIN}" {
		t.Fatalf("topic = %q", profile.Topic)
	}
}

func TestFormatDomainTakenWHMError(t *testing.T) {
	event := &pb.Event{
		Uuid: "new",
		Data: map[string]*structpb.Value{
			"domain": structpb.NewStringValue("example.by"),
			"error":  structpb.NewStringValue("A DNS entry for the domain already exists"),
		},
	}
	if !domainTakenConflict(event) {
		t.Fatal("dns zone error should be treated as a taken domain")
	}
	if topic := formatDomainTakenTopic(EventInfo{}, event); topic != "Домен занят: example.by" {
		t.Fatalf("topic = %q", topic)
	}
}
