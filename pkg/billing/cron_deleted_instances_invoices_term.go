package billing

import (
	"context"

	"connectrpc.com/connect"
	pb "github.com/slntopp/nocloud-proto/billing"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"go.uber.org/zap"
)

// Deleting a service does not touch its invoices, so an unpaid one stays
// with the customer for a service that is gone. This job terminates the
// unpaid start and renewal invoices that the system made (meta.auto_created)
// once every service on them is deleted. Invoices an admin made by hand are
// left alone: they may bill a debt for a service deleted since.

// invoiceOfDeletedInstances says whether an invoice is an unpaid automatic
// start or renewal invoice whose services are all deleted. status maps each
// of its instances to its status; an instance missing from it is not known to
// be deleted, and keeps the invoice.
func invoiceOfDeletedInstances(inv *pb.Invoice, status map[string]statuspb.NoCloudStatus) bool {
	if inv == nil || inv.GetStatus() != pb.BillingStatus_UNPAID {
		return false
	}
	if t := inv.GetType(); t != pb.ActionType_INSTANCE_RENEWAL && t != pb.ActionType_INSTANCE_START {
		return false
	}
	if !inv.GetMeta()["auto_created"].GetBoolValue() || len(inv.GetInstances()) == 0 {
		return false
	}
	for _, uuid := range inv.GetInstances() {
		if st, ok := status[uuid]; !ok || st != statuspb.NoCloudStatus_DEL {
			return false
		}
	}
	return true
}

// TerminateDeletedInstancesInvoicesCronJob terminates the unpaid automatic
// invoices of deleted services.
func (s *BillingServiceServer) TerminateDeletedInstancesInvoicesCronJob(ctx context.Context, log *zap.Logger) {
	log = log.Named("TerminateDeletedInstancesInvoicesCronJob")
	log.Info("Starting terminate deleted instances invoices cron job")

	invoices, err := s.invoices.List(ctx, "")
	if err != nil {
		log.Error("Error listing invoices", zap.Error(err))
		return
	}

	// Instances are read once each, however many invoices they are on.
	known := map[string]statuspb.NoCloudStatus{}
	count := 0
	for _, inv := range invoices {
		if inv == nil || inv.Invoice == nil || inv.GetStatus() != pb.BillingStatus_UNPAID {
			continue
		}
		status := map[string]statuspb.NoCloudStatus{}
		for _, uuid := range inv.GetInstances() {
			st, ok := known[uuid]
			if !ok {
				inst, err := s.instances.Get(ctx, uuid)
				if err != nil || inst == nil || inst.Instance == nil {
					continue
				}
				st = inst.GetStatus()
				known[uuid] = st
			}
			status[uuid] = st
		}
		if !invoiceOfDeletedInstances(inv.Invoice, status) {
			continue
		}

		log := log.With(zap.String("invoice", inv.GetUuid()))
		req := connect.NewRequest(&pb.UpdateInvoiceStatusRequest{
			Uuid:   inv.GetUuid(),
			Status: pb.BillingStatus_TERMINATED,
		})
		if _, err := s.UpdateInvoiceStatus(ctx, req); err != nil {
			log.Error("Failed to terminate invoice of deleted instances", zap.Error(err))
			continue
		}
		log.Info("Terminated invoice of deleted instances")
		count++
	}

	log.Info("Finished terminate deleted instances invoices cron job", zap.Int("terminated", count))
}
