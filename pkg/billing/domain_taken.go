package billing

import (
	"context"
	"strings"

	"github.com/arangodb/go-driver"
	pb "github.com/slntopp/nocloud-proto/billing"
	epb "github.com/slntopp/nocloud-proto/events"
	ipb "github.com/slntopp/nocloud-proto/instances"
	spb "github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/structpb"
)

const hostingTempDomainZone = "7min.page"

// reportPaidTakenDomains opens one support ticket when a paid hosting order
// uses a domain that already belongs to another service. The order stays.
// Unpaid orders do not open this ticket.
func (s *BillingServiceServer) reportPaidTakenDomains(log *zap.Logger, inv *graph.Invoice) {
	if s == nil || s.eventsPublisher == nil || inv == nil || inv.GetType() != pb.ActionType_INSTANCE_START {
		return
	}
	ctx := ctxWithRoot(context.Background())
	for _, id := range inv.GetInstances() {
		if id == "" {
			continue
		}
		s.reportPaidTakenDomain(ctx, log.With(zap.String("instance", id)), id)
	}
}

func (s *BillingServiceServer) reportPaidTakenDomain(ctx context.Context, log *zap.Logger, id string) {
	inst, err := s.instances.GetWithAccess(ctx, driver.NewDocumentID(schema.ACCOUNTS_COL, schema.ROOT_ACCOUNT_KEY), id)
	if err != nil || inst.Instance == nil {
		log.Warn("domain check: instance", zap.Error(err))
		return
	}
	planType := inst.GetBillingPlan().GetType()
	if planType == "" && inst.GetBillingPlan().GetUuid() != "" {
		plan, err := s.plans.Get(ctx, inst.GetBillingPlan())
		if err != nil {
			log.Warn("domain check: plan", zap.Error(err))
			return
		}
		planType = plan.GetType()
	}
	domain := paidHostingDomain(inst.Instance, planType)
	if domain == "" {
		return
	}
	owner, err := s.domainOwnerInstance(ctx, domain, id)
	if err != nil {
		log.Warn("domain check: lookup", zap.Error(err))
		return
	}
	if owner == nil {
		return
	}
	if err := s.eventsPublisher(&epb.Event{
		Uuid: id,
		Key:  "domain_taken",
		Data: map[string]*structpb.Value{
			"domain":            structpb.NewStringValue(domain),
			"existing_instance": structpb.NewStringValue(owner.UUID),
			"existing_title":    structpb.NewStringValue(owner.Title),
		},
	}); err != nil {
		log.Warn("domain check: ticket", zap.Error(err))
		return
	}
	if err := s.markDomainTicket(ctx, id); err != nil {
		log.Warn("domain check: flag", zap.Error(err))
	}
}

// paidHostingDomain is the domain to check after the start invoice is paid.
// An empty result means this instance should not open a ticket.
func paidHostingDomain(inst *ipb.Instance, planType string) string {
	if inst == nil || inst.GetData()["domain_taken_ticket"].GetBoolValue() {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(planType), "cpanel") {
		return ""
	}
	domain := hostingDomain(inst.GetConfig()["domain"].GetStringValue())
	if domain == "" || strings.HasSuffix(domain, "."+hostingTempDomainZone) {
		return ""
	}
	return domain
}

func hostingDomain(raw string) string {
	domain := strings.ToLower(strings.TrimSpace(raw))
	return strings.Trim(domain, ".")
}

type takenDomain struct {
	UUID  string `json:"uuid"`
	Title string `json:"title"`
}

func (s *BillingServiceServer) domainOwnerInstance(ctx context.Context, domain, self string) (*takenDomain, error) {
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

func (s *BillingServiceServer) markDomainTicket(ctx context.Context, id string) error {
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
