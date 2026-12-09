package instances

import (
	"context"
	"strings"

	"github.com/arangodb/go-driver"
	amqp "github.com/rabbitmq/amqp091-go"
	epb "github.com/slntopp/nocloud-proto/events"
	pb "github.com/slntopp/nocloud-proto/instances"
	spb "github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/nocloud/rabbitmq"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const domainTakenTicketKey = "domain_taken"

type eventPublisher func(*epb.Event) error

func newEventPublisher(log *zap.Logger, rbmq rabbitmq.Connection) eventPublisher {
	log = log.Named("Events")
	return func(event *epb.Event) error {
		ch, err := rbmq.Channel()
		if err != nil {
			log.Error("Failed to open a events channel", zap.Error(err))
			return err
		}
		defer ch.Close()
		body, err := proto.Marshal(event)
		if err != nil {
			log.Error("Error while marshalling event", zap.Error(err))
			return err
		}
		if err = ch.PublishWithContext(context.Background(), "", "events", false, false, amqp.Publishing{
			ContentType: "text/plain", Body: body,
		}); err != nil {
			log.Error("Failed to publish event", zap.Error(err))
			return err
		}
		return nil
	}
}

// reportTakenDomain opens one support ticket when a new hosting order uses a
// domain that already belongs to another service. The order itself is kept.
func (s *InstancesServer) reportTakenDomain(ctx context.Context, id string, inst *pb.Instance) {
	if s.events == nil || inst == nil || id == "" {
		return
	}
	domain := hostingDomain(inst.GetConfig()["domain"].GetStringValue())
	if domain == "" || strings.HasSuffix(domain, "."+tempDomainZone) {
		return
	}
	if inst.GetBillingPlan().GetUuid() == "" {
		return
	}
	plan, err := s.bp_ctrl.Get(ctx, inst.GetBillingPlan())
	if err != nil {
		s.log.Warn("domain check: plan", zap.Error(err), zap.String("instance", id))
		return
	}
	if !strings.EqualFold(plan.GetType(), "cpanel") {
		return
	}

	owner, err := s.domainOwnerInstance(ctx, domain, id)
	if err != nil {
		s.log.Warn("domain check: lookup", zap.Error(err), zap.String("instance", id))
		return
	}
	if owner == nil {
		return
	}

	if err := s.events(&epb.Event{
		Uuid: id,
		Key:  domainTakenTicketKey,
		Data: map[string]*structpb.Value{
			"domain":            structpb.NewStringValue(domain),
			"existing_instance": structpb.NewStringValue(owner.UUID),
			"existing_title":    structpb.NewStringValue(owner.Title),
		},
	}); err != nil {
		s.log.Warn("domain check: ticket", zap.Error(err), zap.String("instance", id))
		return
	}
	if err := s.markDomainTicket(ctx, id); err != nil {
		s.log.Warn("domain check: flag", zap.Error(err), zap.String("instance", id))
	}
}

type takenDomain struct {
	UUID  string `json:"uuid"`
	Title string `json:"title"`
}

func (s *InstancesServer) domainOwnerInstance(ctx context.Context, domain, self string) (*takenDomain, error) {
	cursor, err := s.db.Query(ctx, `
FOR i IN @@instances
  FILTER i._key != @self
  FILTER i.status != @del
  FILTER LOWER(TRIM(i.config.domain)) == @domain
  LIMIT 1
  RETURN { uuid: i._key, title: i.title }
`, map[string]interface{}{
		"@instances": schema.INSTANCES_COL,
		"self":       self,
		"del":        int(spb.NoCloudStatus_DEL),
		"domain":     domain,
	})
	if err != nil {
		return nil, err
	}
	defer cursor.Close()
	if !cursor.HasMore() {
		return nil, nil
	}
	var owner takenDomain
	if _, err := cursor.ReadDocument(ctx, &owner); err != nil {
		return nil, err
	}
	if owner.UUID == "" {
		return nil, nil
	}
	return &owner, nil
}

func (s *InstancesServer) markDomainTicket(ctx context.Context, id string) error {
	cursor, err := s.db.Query(ctx, `
LET doc = DOCUMENT(@id)
FILTER doc != null
UPDATE doc WITH {
  data: MERGE(doc.data == null ? {} : doc.data, { domain_taken_ticket: true })
} IN @@instances
`, map[string]interface{}{
		"id":         driver.NewDocumentID(schema.INSTANCES_COL, id),
		"@instances": schema.INSTANCES_COL,
	})
	if err != nil {
		return err
	}
	return cursor.Close()
}

func hostingDomain(raw string) string {
	domain := strings.ToLower(strings.TrimSpace(raw))
	return strings.Trim(domain, ".")
}
