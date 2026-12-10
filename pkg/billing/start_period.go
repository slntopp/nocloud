package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/arangodb/go-driver"
	addonspb "github.com/slntopp/nocloud-proto/billing/addons"
	ipb "github.com/slntopp/nocloud-proto/instances"
	"github.com/slntopp/nocloud/pkg/billing/period"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const startPeriodGrantedKey = period.GrantedKey

const startPeriodRevokedKey = period.RevokedKey

func driverGrantsStartPeriod(spType string) bool {
	return period.DriverGrants(spType)
}

func startCreditRequired(inst *ipb.Instance, addonKinds map[string]addonspb.Kind) bool {
	return period.CreditRequired(inst, addonKinds)
}

func (s *BillingServiceServer) instanceStartCreditsBalance(ctx context.Context, inst *ipb.Instance) (bool, string, error) {
	group, err := s.instances.GetGroup(ctx, driver.NewDocumentID(schema.INSTANCES_COL, inst.GetUuid()).String())
	if err != nil {
		return false, "", fmt.Errorf("failed to get instance services provider: %w", err)
	}
	spType := ""
	if group != nil && group.SP != nil {
		spType = group.SP.GetType()
	}
	if !driverGrantsStartPeriod(spType) {
		return true, spType, nil
	}
	kinds := make(map[string]addonspb.Kind, len(inst.GetAddons()))
	for _, id := range inst.GetAddons() {
		if id == "" {
			continue
		}
		addon, err := s.addons.Get(ctx, id)
		if err != nil {
			return false, spType, fmt.Errorf("failed to get addon %s: %w", id, err)
		}
		kinds[id] = addon.GetKind()
	}
	return startCreditRequired(inst, kinds), spType, nil
}

func grantStartPeriod(inst *ipb.Instance, now int64) {
	period.Grant(inst, now)
}

func rewindStartPeriod(data map[string]*structpb.Value, now int64) {
	period.Rewind(data, now)
}

func (s *BillingServiceServer) rewindGrantedStartPeriod(ctx context.Context, log *zap.Logger, id string) error {
	instOld, err := s.instances.GetWithAccess(ctx, driver.NewDocumentID(schema.ACCOUNTS_COL, schema.ROOT_ACCOUNT_KEY), id)
	if err != nil || instOld.Instance == nil {
		return fmt.Errorf("failed to get instance to rewind start period: %w", err)
	}
	if !instOld.GetData()[startPeriodGrantedKey].GetBoolValue() {
		return nil
	}
	instOld.Uuid = instOld.Key
	instNew := graph.Instance{Instance: proto.Clone(instOld.Instance).(*ipb.Instance)}
	rewindStartPeriod(instNew.Data, time.Now().Unix())
	log.Info("Rewinding prepaid period granted by the start invoice", zap.String("instance", id))
	if err := s.instances.Update(ctx, "", instNew.Instance, instOld.Instance); err != nil {
		return fmt.Errorf("failed to rewind start period: %w", err)
	}
	return nil
}

func alignPaymentDate(start int64, end int64, length int64, inst *ipb.Instance) int64 {
	return period.AlignPaymentDate(start, end, length, inst)
}
