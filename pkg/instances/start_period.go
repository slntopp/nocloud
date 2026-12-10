package instances

import (
	"context"
	"fmt"
	"time"

	"github.com/arangodb/go-driver"
	addonspb "github.com/slntopp/nocloud-proto/billing/addons"
	pb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/billing/period"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
)

func (s *InstancesServer) grantPrepaidStart(ctx context.Context, inst *pb.Instance) error {
	if inst.GetData()[period.GrantedKey].GetBoolValue() {
		return nil
	}
	group, err := s.ctrl.GetGroup(ctx, driver.NewDocumentID(schema.INSTANCES_COL, inst.GetUuid()).String())
	if err != nil {
		return fmt.Errorf("failed to get instance services provider: %w", err)
	}
	spType := ""
	if group != nil && group.SP != nil {
		spType = group.SP.GetType()
	}
	kinds := map[string]addonspb.Kind{}
	if period.DriverGrants(spType) {
		for _, id := range inst.GetAddons() {
			if id == "" {
				continue
			}
			addon, err := s.addons.Get(ctx, id)
			if err != nil {
				return fmt.Errorf("failed to get addon %s: %w", id, err)
			}
			kinds[id] = addon.GetKind()
		}
	}
	if !applyAdminStartPeriod(inst, spType, kinds, time.Now().Unix()) {
		return nil
	}
	s.log.Info("Granting prepaid period on admin start", zap.String("instance", inst.GetUuid()), zap.String("driver", spType))
	return nil
}

func applyAdminStartPeriod(inst *pb.Instance, spType string, kinds map[string]addonspb.Kind, now int64) bool {
	if inst.GetData()[period.GrantedKey].GetBoolValue() {
		return false
	}
	if !period.DriverGrants(spType) {
		return false
	}
	if period.CreditRequired(inst, kinds) {
		return false
	}
	period.Grant(inst, now)
	return true
}
