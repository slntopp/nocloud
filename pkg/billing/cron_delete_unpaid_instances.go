package billing

import (
	"context"
	"time"

	"connectrpc.com/connect"
	pb "github.com/slntopp/nocloud-proto/billing"
	ipb "github.com/slntopp/nocloud-proto/instances"
	stpb "github.com/slntopp/nocloud-proto/states"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/graph"
	"go.uber.org/zap"
)

// A product can have the core clean up a service that nobody pays for:
//
//	meta:
//	  delete_unpaid_after: 604800   # seconds past the invoice's deadline
//
// Once an automatic renewal invoice for such a service has stayed unpaid that
// long past its deadline, and the service is suspended for it, the invoice is
// terminated and the service deleted. A paid trial that the customer walked
// away from thus goes away by itself instead of hanging suspended, with its
// invoice, for good. Products without the key are never touched.

// DeleteUnpaidAfterKey is the product meta key holding, in seconds, how long a
// renewal invoice may stay unpaid past its deadline before the core deletes
// the suspended service.
const DeleteUnpaidAfterKey = "delete_unpaid_after"

// deleteUnpaidAfter is the product's delete_unpaid_after in seconds; 0 when
// the product does not ask for it.
func deleteUnpaidAfter(product *pb.Product) int64 {
	if product == nil {
		return 0
	}
	after := int64(product.GetMeta()[DeleteUnpaidAfterKey].GetNumberValue())
	if after < 0 {
		return 0
	}
	return after
}

// unpaidCleanupDue says whether an unpaid renewal invoice with this deadline
// lets the core delete the instance now: the product asks for it, the
// instance is suspended, and the grace period has run out.
func unpaidCleanupDue(inst *ipb.Instance, product *pb.Product, deadline, now int64) bool {
	after := deleteUnpaidAfter(product)
	if after == 0 || inst == nil {
		return false
	}
	if inst.GetState().GetState() != stpb.NoCloudState_SUSPENDED {
		return false
	}
	return now >= deadline+after
}

// renewalInvoiceDeadline is when the invoice was due: its deadline, or when it
// was made if it has none.
func renewalInvoiceDeadline(inv *pb.Invoice) int64 {
	if inv.GetDeadline() > 0 {
		return inv.GetDeadline()
	}
	return inv.GetCreated()
}

// instanceProduct is the product an instance is billed for, from the current
// plan when it is still there and from the instance's own copy otherwise.
func instanceProduct(plans map[string]*graph.BillingPlan, inst *ipb.Instance) *pb.Product {
	key := inst.GetProduct()
	if plan := plans[inst.GetBillingPlan().GetUuid()]; plan != nil && plan.Plan != nil {
		if product := plan.GetProducts()[key]; product != nil {
			return product
		}
	}
	return inst.GetBillingPlan().GetProducts()[key]
}

// DeleteUnpaidInstancesCronJob terminates automatic renewal invoices left
// unpaid past their product's delete_unpaid_after and deletes their suspended
// instances. An invoice is handled as a whole: when any of its live instances
// does not qualify, the invoice and all its instances stay as they are.
func (s *BillingServiceServer) DeleteUnpaidInstancesCronJob(ctx context.Context, log *zap.Logger) {
	log = log.Named("DeleteUnpaidInstancesCronJob")
	log.Info("Starting delete unpaid instances cron job")

	invoices, err := s.invoices.List(ctx, "")
	if err != nil {
		log.Error("Error listing invoices", zap.Error(err))
		return
	}

	plans := make(map[string]*graph.BillingPlan)
	list, err := s.plans.List(ctx, "")
	if err != nil {
		log.Error("Error listing plans", zap.Error(err))
		return
	}
	for _, p := range list {
		if p != nil && p.Plan != nil {
			plans[p.GetUuid()] = p
		}
	}

	now := time.Now().Unix()
	count := 0
	for _, inv := range invoices {
		if inv == nil || inv.Invoice == nil {
			continue
		}
		if inv.GetType() != pb.ActionType_INSTANCE_RENEWAL || inv.GetStatus() != pb.BillingStatus_UNPAID {
			continue
		}
		if !inv.GetMeta()["auto_created"].GetBoolValue() || len(inv.GetInstances()) == 0 {
			continue
		}
		log := log.With(zap.String("invoice", inv.GetUuid()))
		deadline := renewalInvoiceDeadline(inv.Invoice)

		targets := make([]*ipb.Instance, 0, len(inv.GetInstances()))
		due := true
		for _, uuid := range inv.GetInstances() {
			inst, err := s.instances.Get(ctx, uuid)
			if err != nil || inst == nil || inst.Instance == nil {
				log.Warn("Failed to get invoice instance", zap.String("instance", uuid), zap.Error(err))
				due = false
				break
			}
			if inst.GetStatus() == statuspb.NoCloudStatus_DEL {
				continue
			}
			if !unpaidCleanupDue(inst.Instance, instanceProduct(plans, inst.Instance), deadline, now) {
				due = false
				break
			}
			targets = append(targets, inst.Instance)
		}
		if !due || len(targets) == 0 {
			continue
		}

		req := connect.NewRequest(&pb.UpdateInvoiceStatusRequest{
			Uuid:   inv.GetUuid(),
			Status: pb.BillingStatus_TERMINATED,
		})
		if _, err := s.UpdateInvoiceStatus(ctx, req); err != nil {
			log.Error("Failed to terminate unpaid invoice", zap.Error(err))
			continue
		}
		for _, inst := range targets {
			log := log.With(zap.String("instance", inst.GetUuid()))
			if err := s.instances.SetState(ctx, inst, stpb.NoCloudState_DELETED); err != nil {
				log.Error("Failed to set deleted state", zap.Error(err))
				continue
			}
			if err := s.instances.SetStatus(ctx, inst, statuspb.NoCloudStatus_DEL); err != nil {
				log.Error("Failed to delete unpaid instance", zap.Error(err))
				continue
			}
			log.Info("Deleted unpaid instance")
			count++
		}
	}

	log.Info("Finished delete unpaid instances cron job", zap.Int("deleted", count))
}
