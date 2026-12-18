/*
Copyright © 2021-2023 Nikita Ivanovski info@slnt-opp.xyz

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package services

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/slntopp/nocloud/pkg/nocloud/rabbitmq"

	"github.com/arangodb/go-driver"
	"github.com/cskr/pubsub"
	"github.com/slntopp/nocloud-proto/access"
	bpb "github.com/slntopp/nocloud-proto/billing"
	driverpb "github.com/slntopp/nocloud-proto/drivers/instance/vanilla"
	elpb "github.com/slntopp/nocloud-proto/events_logging"
	proto "github.com/slntopp/nocloud-proto/instances"
	pb "github.com/slntopp/nocloud-proto/services"
	stpb "github.com/slntopp/nocloud-proto/settings"
	spb "github.com/slntopp/nocloud-proto/states"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud"
	"github.com/slntopp/nocloud/pkg/nocloud/roles"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	sc "github.com/slntopp/nocloud/pkg/settings/client"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type ServicesServer struct {
	pb.UnimplementedServicesServiceServer
	db        driver.Database
	ctrl      graph.ServicesController
	sp_ctrl   graph.ServicesProvidersController
	ns_ctrl   graph.NamespacesController
	acc_ctrl  graph.AccountsController
	cur_ctrl  graph.CurrencyController
	instances graph.InstancesController
	plans     graph.BillingPlansController
	ca        graph.CommonActionsController

	drivers map[string]driverpb.DriverServiceClient

	billing bpb.BillingServiceClient

	ps *pubsub.PubSub

	log *zap.Logger
}

func NewServicesServer(_log *zap.Logger, db driver.Database, ps *pubsub.PubSub, conn rabbitmq.Connection) *ServicesServer {
	log := _log.Named("ServicesServer")
	log.Debug("New Services Server Creating")

	return &ServicesServer{
		log: log, db: db, ctrl: graph.NewServicesController(log, db, conn),
		sp_ctrl:   graph.NewServicesProvidersController(log, db),
		ns_ctrl:   graph.NewNamespacesController(log, db),
		acc_ctrl:  graph.NewAccountsController(log, db),
		cur_ctrl:  graph.NewCurrencyController(log, db),
		instances: graph.NewInstancesController(log, db, conn),
		plans:     graph.NewBillingPlansController(log, db),
		ca:        graph.NewCommonActionsController(log, db),
		drivers:   make(map[string]driverpb.DriverServiceClient),
		ps:        ps,
	}
}

type InstancesGroupDriverContext struct {
	sp     *graph.ServicesProvider
	client *driverpb.DriverServiceClient
}

func (s *ServicesServer) RegisterDriver(type_key string, client driverpb.DriverServiceClient) {
	s.drivers[type_key] = client
}

func (s *ServicesServer) SetupSettingsClient(stC stpb.SettingsServiceClient, internal_token string) {
	sc.Setup(
		s.log, metadata.AppendToOutgoingContext(
			context.Background(), "authorization", "bearer "+internal_token,
		), &stC,
	)

	var ibps InstanceBillingPlanSettings
	err := sc.Fetch(IBPSKey, &ibps, defaultBillingPlanSettings)
	if err != nil {
		s.log.Error("Error fetching instance billing plan settings", zap.Error(err))
	}
}

func (s *ServicesServer) SetupBillingClient(bC bpb.BillingServiceClient) {
	s.billing = bC
}

type InstanceBillingPlanSettings struct {
	Required bool `json:"required"` // each instance must have it
}

const IBPSKey = "instance-billing-plan-settings"

var (
	defaultBillingPlanSettings = &sc.Setting[InstanceBillingPlanSettings]{
		Value: InstanceBillingPlanSettings{
			Required: true,
		},
		Description: "Instances Billing Plans Settings",
		Level:       access.Level_ADMIN,
	}
)

var getStatusQuey = `
	LET acc = DOCUMENT(@account)
	return acc.suspended
`

func (s *ServicesServer) CheckRequestorStatus(ctx context.Context, id driver.DocumentID) bool {
	cur, _ := s.db.Query(ctx, getStatusQuey, map[string]interface{}{
		"account": id,
	})

	isSuspended := false

	for cur.HasMore() {
		cur.ReadDocument(ctx, &isSuspended)
	}

	return isSuspended
}

// DoTestServiceConfig tests every group of the service.
func (s *ServicesServer) DoTestServiceConfig(ctx context.Context, log *zap.Logger, service *pb.Service) (*pb.TestConfigResponse, error) {
	test, err := s.testGroups(ctx, log, service.GetInstancesGroups())
	if err != nil {
		return nil, err
	}
	return test.response, nil
}

// driverTestTimeout is how long a driver may take to test one group. A driver that stays silent
// longer counts as not answering.
var driverTestTimeout = 30 * time.Second

// configTest is the outcome of testing instances groups.
type configTest struct {
	response *pb.TestConfigResponse
	// driversDown has the types of the tested groups whose driver did not answer. Each of them
	// added exactly one entry to response.Errors.
	driversDown []string
}

// err is what Create and Update answer when the test did not pass. Config that a check or a driver
// refused is InvalidArgument. When the only thing wrong is a driver that did not answer, the config
// is unverified rather than wrong, and the answer is Unavailable, so a client can tell "fix the
// order" from "try again later". Both are connect errors: connect sends any other error as Unknown.
func (t *configTest) err() error {
	if t.response.GetResult() {
		return nil
	}
	if len(t.driversDown) > 0 && len(t.response.GetErrors()) == len(t.driversDown) {
		return connect.NewError(connect.CodeUnavailable,
			fmt.Errorf("%s is temporarily unavailable, try again later", strings.Join(t.driversDown, ", ")))
	}
	return connect.NewError(connect.CodeInvalidArgument,
		fmt.Errorf("Config didn't pass test. Errors: %v", t.response.GetErrors()))
}

// driverDown tells a driver that did not answer (stopped, unreachable, too slow) from one that
// answered with an error of its own.
func driverDown(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// testGroups runs the billing plan checks and the driver's config test for each of the groups.
func (s *ServicesServer) testGroups(ctx context.Context, log *zap.Logger, groups []*proto.InstancesGroup) (*configTest, error) {
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Requestor", zap.String("id", requestor))

	response := &pb.TestConfigResponse{Result: true, Errors: make([]*pb.TestConfigError, 0)}
	test := &configTest{response: response}

	var ibps InstanceBillingPlanSettings
	err := sc.Fetch(IBPSKey, &ibps, defaultBillingPlanSettings)
	if err != nil {
		log.Error("Error fetching instance billing plan settings", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error while fetching Instance Billing Plan Settings")
	}
	log.Debug("Instance billing plan settings", zap.Any("settings", ibps))

	bp_cache := make(map[string]*bpb.Plan)

	log.Debug("Init validation", zap.Int("amount", len(groups)))
	for _, group := range groups {
		log.Debug("Validating Instances Group", zap.Any("group", group))
		groupType := group.GetType()

		for _, instance := range group.GetInstances() {
			if instance.Status == statuspb.NoCloudStatus_DEL {
				continue
			}
			log.Debug("Instance BillingPlan is", zap.Bool("provided", instance.BillingPlan != nil))
			if ibps.Required && instance.BillingPlan == nil {
				response.Result = false
				log.Error("ibps req", zap.Bool("ibps", ibps.Required))
				log.Error("instance.BillingPlan", zap.Any("bill plan", instance.BillingPlan))
				terr := pb.TestConfigError{
					Error:         "Instance has no billing plan and no default is set",
					Instance:      instance.Title,
					InstanceGroup: group.Title,
				}
				response.Errors = append(response.Errors, &terr)
				continue
			}
			if instance.BillingPlan != nil && instance.BillingPlan.Uuid != "" {
				_, ok := bp_cache[instance.BillingPlan.Uuid]
				if !ok {
					_, err := s.billing.GetPlan(ctx, instance.BillingPlan)
					if err != nil {
						response.Result = false
						log.Error("instance.BillingPlan", zap.Any("bill plan", instance.BillingPlan))
						terr := pb.TestConfigError{
							Error:         "Billing plan not exist, check it",
							Instance:      instance.Title,
							InstanceGroup: group.Title,
						}
						response.Errors = append(response.Errors, &terr)
						continue
					}
				}

				inst_ctrl := s.ctrl.IGController().Instances()
				old_instance, _ := inst_ctrl.Get(ctx, instance.GetUuid())

				var equal = false

				if old_instance != nil {
					oldRes := old_instance.GetResources()
					newRes := instance.GetResources()

					log.Debug("res", zap.Any("oldRes", oldRes))
					log.Debug("res", zap.Any("newRes", newRes))

					equal = reflect.DeepEqual(oldRes, newRes)
					log.Debug("equal", zap.Bool("equal", equal))
				}

				if !equal {
					err := inst_ctrl.CheckEdgeExist(ctx, group.GetSp(), instance)

					if err != nil {
						response.Result = false
						log.Error("IGCONTROLLER err", zap.String("err", err.Error()))
						terr := pb.TestConfigError{
							Error:         err.Error(),
							Instance:      instance.Title,
							InstanceGroup: group.Title,
						}
						response.Errors = append(response.Errors, &terr)
						continue
					}
				}

				err = inst_ctrl.ValidateBillingPlan(ctx, group.GetSp(), instance)
				if err != nil {
					response.Result = false
					log.Error("IGCONTROLLER err", zap.String("err", err.Error()))
					terr := pb.TestConfigError{
						Error:         err.Error(),
						Instance:      instance.Title,
						InstanceGroup: group.Title,
					}
					response.Errors = append(response.Errors, &terr)
					continue
				}
			}
		}

		config_err := pb.TestConfigError{
			InstanceGroup: group.Title,
		}

		client, ok := s.drivers[groupType]
		if !ok {
			response.Result = false
			log.Error("Not such driver", zap.Any("any", client))
			config_err.Error = fmt.Sprintf("Driver Type '%s' not registered", groupType)
			response.Errors = append(
				response.Errors, &config_err,
			)
			continue
		}

		sp, err := s.sp_ctrl.Get(ctx, group.GetSp())
		if err != nil {
			response.Result = false
			log.Error("Sp ctrl get", zap.String("any", err.Error()))
			config_err.Error = fmt.Sprintf("Error getting sp %s while validating group '%s': %v",
				group.GetSp(), group.Title, err)
			response.Errors = append(response.Errors, &config_err)
			continue
		}
		testCtx, cancel := context.WithTimeout(ctx, driverTestTimeout)
		res, err := client.TestInstancesGroupConfig(testCtx, &proto.TestInstancesGroupConfigRequest{
			Group: group,
			Sp:    sp.ServicesProvider,
		})
		cancel()
		if err != nil && driverDown(err) {
			// The transport error names internal hosts: it goes to the log, not to the client
			log.Error("Driver did not answer the config test", zap.String("type", groupType),
				zap.String("group", group.GetUuid()), zap.Error(err))
			response.Result = false
			config_err.Error = fmt.Sprintf("Driver of type '%s' is not available", groupType)
			response.Errors = append(response.Errors, &config_err)
			test.driversDown = append(test.driversDown, groupType)
			continue
		}
		if err != nil {
			log.Error("Test ig config err", zap.String("any", err.Error()))
			response.Result = false
			config_err.Error = fmt.Sprintf("Error validating group '%s': %v", group.Title, err)
			response.Errors = append(response.Errors, &config_err)
			continue
		}
		if !res.GetResult() {
			response.Result = false
			log.Error("No result", zap.Bool("asdqwe", res.GetResult()))
			errors := make([]*pb.TestConfigError, 0)
			for _, confErr := range res.Errors {
				errors = append(errors, &pb.TestConfigError{
					Error:         confErr.Error,
					Instance:      confErr.Instance,
					InstanceGroup: group.Title,
				})
			}
			response.Errors = append(response.Errors, errors...)
			continue
		}
		log.Debug("Validated Instances Group", zap.String("group", group.Title))
	}

	return test, nil
}

func (s *ServicesServer) TestConfig(ctx context.Context, _request *connect.Request[pb.CreateRequest]) (*connect.Response[pb.TestConfigResponse], error) {
	log := s.log.Named("TestServiceConfig")
	request := _request.Msg
	log.Debug("Request received", zap.Any("request", request))

	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	ns, err := s.ns_ctrl.Get(ctx, request.GetNamespace())
	if err != nil {
		s.log.Debug("Error getting namespace", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Namespace not found")
	}
	// Checking if requestor has access to Namespace Service going to be put in
	ok := s.ca.HasAccess(ctx, requestor, ns.ID, access.Level_ADMIN)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Namespace")
	}

	response, err := s.DoTestServiceConfig(ctx, log, request.GetService())
	return connect.NewResponse(response), err
}

func (s *ServicesServer) Create(ctx context.Context, _request *connect.Request[pb.CreateRequest]) (*connect.Response[pb.Service], error) {
	log := s.log.Named("CreateService")
	request := _request.Msg
	log.Debug("Request received", zap.Any("request", request))

	requestor := ctx.Value(nocloud.NoCloudAccount).(string)

	requestorDoc := driver.NewDocumentID(schema.ACCOUNTS_COL, requestor)
	isSuspended := s.CheckRequestorStatus(ctx, requestorDoc)

	if isSuspended && requestor != schema.ROOT_ACCOUNT_KEY {
		return nil, status.Error(codes.Unavailable, "Requestor account is suspended")
	}

	ns, err := s.ns_ctrl.Get(ctx, request.GetNamespace())
	if err != nil {
		s.log.Debug("Error getting namespace", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Namespace not found")
	}
	// Checking if requestor has access to Namespace Service going to be put in
	ok := s.ca.HasAccess(ctx, requestor, ns.ID, access.Level_ADMIN)
	if !ok {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Namespace")
	}

	service := request.GetService()
	contexts := make(map[string]*InstancesGroupDriverContext)

	if err := s.keepProviderOwnedData(ctx, log, requestor, service, nil); err != nil {
		return nil, err
	}

	test, err := s.testGroups(ctx, log, service.GetInstancesGroups())
	if err != nil {
		return nil, err
	} else if err := test.err(); err != nil {
		return nil, err
	}

	doc, err := s.ctrl.Create(ctx, service)
	if err != nil {
		log.Error("Error while creating service", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error while creating Service")
	}

	err = s.ctrl.Join(ctx, doc, &ns, access.Level_ADMIN, roles.OWNER)
	if err != nil {
		log.Error("Error while joining service to namespace", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error while joining service to namespace")
	}

	for i, group := range service.GetInstancesGroups() {
		if group.Title == "" {
			return nil, status.Errorf(codes.InvalidArgument, "InstancesGroup #%d has no title", i)
		}

		if group.Sp == nil || group.GetSp() == "" {
			log.Error("Error no ServicesProvider UUID given")
			return nil, status.Errorf(codes.InvalidArgument, "Error no ServicesProvider UUID given for InstancesGroup(%s)", group.GetTitle())
		}
		sp_id := group.GetSp()
		sp, err := s.sp_ctrl.Get(ctx, sp_id)
		if err != nil {
			log.Error("Error getting ServiceProvider", zap.Error(err), zap.String("id", sp_id))
			return nil, status.Errorf(codes.InvalidArgument, "Error getting ServiceProvider(%s)", sp_id)
		}

		groupType := group.GetType()
		client, ok := s.drivers[groupType]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Driver of type '%s' not registered", groupType)
		}
		contexts[group.GetUuid()] = &InstancesGroupDriverContext{sp, &client}
	}

	for _, group := range service.GetInstancesGroups() {
		c, ok := contexts[group.GetUuid()]
		if !ok {
			log.Debug("Instance Group has no context", zap.String("group", group.GetUuid()), zap.String("service", service.GetUuid()))
			continue
		}
		sp := c.sp

		err = s.ctrl.IGController().Provide(ctx, group.Uuid, sp.Uuid)
		if err != nil {
			log.Error("Error linking group to ServiceProvider", zap.Any("service_provider", sp.GetUuid()), zap.Any("group", group), zap.Error(err))
			continue
		}
		log.Debug("Created Group", zap.Any("group", group))
	}

	return connect.NewResponse(service), nil
}

func (s *ServicesServer) Update(ctx context.Context, _service *connect.Request[pb.Service]) (*connect.Response[pb.Service], error) {
	log := s.log.Named("UpdateService")
	service := _service.Msg
	log.Debug("Request received", zap.Any("service", service))

	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Requestor", zap.String("id", requestor))

	docID := driver.NewDocumentID(schema.SERVICES_COL, service.Uuid)
	okAdmin := s.ca.HasAccess(ctx, requestor, docID, access.Level_ADMIN)
	okRoot := s.ca.HasAccess(ctx, requestor, docID, access.Level_ROOT)

	requestorDoc := driver.NewDocumentID(schema.ACCOUNTS_COL, requestor)
	isSuspended := s.CheckRequestorStatus(ctx, requestorDoc)

	if !okAdmin {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to perform Update")
	}

	if isSuspended && !okRoot {
		return nil, status.Error(codes.Unavailable, "Requestor account is suspended")
	}

	stored, err := s.ctrl.Get(ctx, requestor, service.GetUuid())
	if err != nil {
		log.Debug("Error getting Service from DB", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not found")
	}
	if err := s.keepProviderOwnedData(ctx, log, requestor, service, stored); err != nil {
		return nil, err
	}

	// The client sends the whole service, because groups left out are deleted. Only the groups this
	// request adds or changes are tested: the others were tested when they were written, and the
	// state of their drivers must not decide whether another group can be saved.
	changed := changedGroups(service, stored)
	log.Debug("Groups to test", zap.Int("changed", len(changed)), zap.Int("sent", len(service.GetInstancesGroups())))
	test, err := s.testGroups(ctx, log, changed)
	if err != nil {
		return nil, err
	} else if err := test.err(); err != nil {
		return nil, err
	}

	err = s.ctrl.Update(ctx, service, true)
	if err != nil {
		log.Error("Error while updating service", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error while updating Service")
	}

	service, err = s.ctrl.Get(ctx, requestor, service.GetUuid())
	if err != nil {
		log.Debug("Error getting Service from DB after Patch", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not Found in DB after Patch")
	}
	return connect.NewResponse(service), nil
}

// keepProviderOwnedData keeps what only the provider or a platform admin sets on a non-admin's
// instances: data and admin config are reset to their stored values, and a product change on a
// lock_product plan is refused.
func (s *ServicesServer) keepProviderOwnedData(ctx context.Context, log *zap.Logger, requestor string, service, stored *pb.Service) error {
	if s.ca.HasAccess(ctx, requestor, driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY), access.Level_ADMIN) {
		return nil
	}

	storedInstances := make(map[string]*proto.Instance)
	for _, group := range stored.GetInstancesGroups() {
		for _, inst := range group.GetInstances() {
			storedInstances[inst.GetUuid()] = inst
		}
	}

	for _, group := range service.GetInstancesGroups() {
		for _, inst := range group.GetInstances() {
			storedInst, isStored := storedInstances[inst.GetUuid()]
			data := storedInst.GetData()
			if !reflect.DeepEqual(inst.GetData(), data) {
				log.Warn("Dropping tenant-supplied instance data",
					zap.String("instance", inst.GetUuid()), zap.String("requestor", requestor))
			}
			inst.Data = data
			if graph.KeepAdminConfig(inst, storedInst) {
				log.Warn("Dropping tenant-supplied admin config",
					zap.String("instance", inst.GetUuid()), zap.String("requestor", requestor))
			}
			if !isStored {
				continue
			}
			locked, err := graph.LockedProductChange(ctx, s.plans, inst, storedInst)
			if err != nil {
				log.Error("Failed to check the product lock", zap.String("instance", inst.GetUuid()), zap.Error(err))
				return status.Error(codes.Internal, "Failed to check the billing plan")
			}
			if locked {
				log.Warn("Refusing a product change on a locked plan",
					zap.String("instance", inst.GetUuid()), zap.String("requestor", requestor))
				return status.Error(codes.PermissionDenied, "Only an admin can change the product of this instance")
			}
		}
	}
	return nil
}

// changedGroups returns the groups of an Update request that are not stored yet or differ from
// their stored version.
func changedGroups(service, stored *pb.Service) []*proto.InstancesGroup {
	storedGroups := make(map[string]*proto.InstancesGroup)
	for _, group := range stored.GetInstancesGroups() {
		storedGroups[group.GetUuid()] = group
	}

	changed := make([]*proto.InstancesGroup, 0)
	for _, group := range service.GetInstancesGroups() {
		storedGroup, isStored := storedGroups[group.GetUuid()]
		if !isStored || !sameGroup(group, storedGroup) {
			changed = append(changed, group)
		}
	}
	return changed
}

// sameGroup reports whether writing group over stored would leave the group and its instances as
// they are. It compares what a client can set and ignores what the write ignores or the server
// owns. Anything it is not sure about counts as a change, which only means the group is tested.
func sameGroup(group, stored *proto.InstancesGroup) bool {
	// sp is not compared: it is set when the group is created and an update never moves it
	if group.GetType() != stored.GetType() || group.GetTitle() != stored.GetTitle() ||
		!sameValues(group.GetConfig(), stored.GetConfig()) ||
		!sameValues(group.GetResources(), stored.GetResources()) {
		return false
	}

	storedInstances := make(map[string]*proto.Instance)
	for _, inst := range stored.GetInstances() {
		storedInstances[inst.GetUuid()] = inst
	}
	sent := make(map[string]bool)
	for _, inst := range group.GetInstances() {
		storedInst, isStored := storedInstances[inst.GetUuid()]
		if !isStored {
			return false
		}
		sent[inst.GetUuid()] = true
		// The write leaves a deleted instance alone, whatever the request has for it
		if storedInst.GetStatus() == statuspb.NoCloudStatus_DEL {
			continue
		}
		if !gproto.Equal(comparableInstance(inst, storedInst), comparableInstance(storedInst, nil)) {
			return false
		}
	}
	// An instance left out of the request is deleted, unless it already is
	for uuid, inst := range storedInstances {
		if !sent[uuid] && inst.GetStatus() != statuspb.NoCloudStatus_DEL {
			return false
		}
	}
	return true
}

func sameValues(a, b map[string]*structpb.Value) bool {
	return gproto.Equal(&structpb.Struct{Fields: a}, &structpb.Struct{Fields: b})
}

// comparableInstance returns a copy of inst without the fields the server sets or computes itself,
// and with the billing plan cut down to its uuid, which is all a client has to send. A product
// left out of the request keeps its stored value, so it is taken from stored. A plan left out is
// a change: the write removes it.
func comparableInstance(inst, stored *proto.Instance) *proto.Instance {
	c := gproto.Clone(inst).(*proto.Instance)
	c.Status = statuspb.NoCloudStatus_UNSPECIFIED
	c.State = nil
	c.Hash = ""
	c.Access = nil
	c.Period = nil
	c.Estimate = 0

	plan := c.GetBillingPlan().GetUuid()
	c.BillingPlan = nil
	if plan != "" {
		c.BillingPlan = &bpb.Plan{Uuid: plan}
	}

	product := stored.GetProduct()
	if c.Product != nil {
		product = c.GetProduct()
	}
	c.Product = nil
	if product != "" {
		c.Product = &product
	}

	if c.Meta != nil && gproto.Size(c.Meta) == 0 {
		c.Meta = nil
	}
	return c
}

func (s *ServicesServer) Up(ctx context.Context, _request *connect.Request[pb.UpRequest]) (*connect.Response[pb.UpResponse], error) {
	log := s.log.Named("Up")
	request := _request.Msg
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Request received", zap.Any("request", request), zap.String("requestor", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not found")
	}
	log.Debug("Found Service", zap.Any("service", service))

	if service.GetAccess().GetLevel() < access.Level_ADMIN {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Service")
	}

	if service.GetStatus() == statuspb.NoCloudStatus_SUS {
		return nil, status.Error(codes.PermissionDenied, "Can't deploy suspended service")
	}

	contexts := make(map[string]*InstancesGroupDriverContext)

	for _, group := range service.GetInstancesGroups() {
		sp_id := group.GetSp()
		sp, err := s.sp_ctrl.Get(ctx, sp_id)
		if err != nil {
			log.Error("Error getting ServiceProvider", zap.Error(err), zap.String("id", sp_id))
			return nil, status.Errorf(codes.InvalidArgument, "Error getting ServiceProvider(%s)", sp_id)
		}

		groupType := group.GetType()
		client, ok := s.drivers[groupType]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Driver of type '%s' not registered", groupType)
		}
		contexts[group.GetUuid()] = &InstancesGroupDriverContext{sp, &client}
	}

	err = s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_PROC)
	if err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	result := &pb.UpResponse{Errors: make([]*pb.UpError, 0)}
	for _, group := range service.GetInstancesGroups() {
		c, ok := contexts[group.GetUuid()]
		if !ok {
			log.Debug("Instance Group has no context", zap.String("group", group.GetUuid()), zap.String("service", service.GetUuid()))
			continue
		}
		client := *c.client
		sp := c.sp

		group.Status = statuspb.NoCloudStatus_UP

		response, err := client.Up(ctx, &driverpb.UpRequest{Group: group, ServicesProvider: sp.ServicesProvider})
		if err != nil {
			log.Error("Error deploying group", zap.Any("service_provider", sp), zap.Any("group", group), zap.Error(err))
			result.Errors = append(result.Errors, &pb.UpError{
				Data: map[string]string{
					"group": group.GetUuid(),
					"error": err.Error(),
				},
			})
			continue
		}

		err = s.ctrl.IGController().SetStatus(ctx, group, statuspb.NoCloudStatus_UP)
		if err != nil {
			log.Error("Error updating InstancesGroup", zap.Error(err), zap.Any("IG", group))
		}

		log.Debug("Up Request Result", zap.Any("response", response))

		if len(group.Instances) != len(response.GetGroup().GetInstances()) {
			log.Error("Instances config changed by Driver")
			result.Errors = append(result.Errors, &pb.UpError{
				Data: map[string]string{
					"group": group.GetUuid(),
					"error": "Instances config changed by Driver",
				},
			})
			continue
		}

		for _, inst := range group.GetInstances() {
			if inst.GetStatus() == statuspb.NoCloudStatus_DEL {
				continue
			}
			s.ctrl.IGController().Instances().SetStatus(ctx, inst, statuspb.NoCloudStatus_UP)
		}

		log.Debug("Updated Group", zap.Any("group", group))
	}

	service.Status = statuspb.NoCloudStatus_UP
	log.Debug("Updated Service", zap.Any("service", service))

	event := elpb.Event{
		Entity:    schema.SERVICES_COL,
		Uuid:      service.GetUuid(),
		Scope:     "database",
		Action:    "up",
		Requestor: requestor,
		Ts:        time.Now().Unix(),
		Snapshot: &elpb.Snapshot{
			Diff: "",
		},
	}

	err = s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_UP)
	if err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		event.Rc = 1
		nocloud.Log(log, &event)
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	event.Rc = 0
	nocloud.Log(log, &event)

	return connect.NewResponse(result), nil
}

func (s *ServicesServer) Suspend(ctx context.Context, _request *connect.Request[pb.SuspendRequest]) (*connect.Response[pb.SuspendResponse], error) {
	log := s.log.Named("Suspend")
	request := _request.Msg
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Request received", zap.Any("request", request), zap.String("requestor", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not found")
	}
	log.Debug("Found Service", zap.Any("service", service))

	if service.GetAccess().GetLevel() < access.Level_ROOT {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Service")
	}

	for _, group := range service.GetInstancesGroups() {
		groupController := s.ctrl.IGController()
		instancesController := groupController.Instances()

		if err := groupController.SetStatus(ctx, group, statuspb.NoCloudStatus_SUS); err != nil {
			return nil, err
		}
		for _, inst := range group.GetInstances() {
			if inst.GetStatus() == statuspb.NoCloudStatus_DEL {
				continue
			}
			if err := instancesController.SetStatus(ctx, inst, statuspb.NoCloudStatus_SUS); err != nil {
				return nil, err
			}
		}
	}

	event := elpb.Event{
		Entity:    schema.SERVICES_COL,
		Uuid:      service.GetUuid(),
		Scope:     "database",
		Action:    "suspend",
		Requestor: requestor,
		Ts:        time.Now().Unix(),
		Snapshot: &elpb.Snapshot{
			Diff: "",
		},
	}

	if err := s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_SUS); err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		event.Rc = 1
		nocloud.Log(log, &event)
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	event.Rc = 0
	nocloud.Log(log, &event)

	return connect.NewResponse(&pb.SuspendResponse{}), nil
}

func (s *ServicesServer) Unsuspend(ctx context.Context, _request *connect.Request[pb.UnsuspendRequest]) (*connect.Response[pb.UnsuspendResponse], error) {
	log := s.log.Named("Unsuspend")
	request := _request.Msg
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Request received", zap.Any("request", request), zap.String("requestor", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not found")
	}
	log.Debug("Found Service", zap.Any("service", service))

	if service.GetAccess().GetLevel() < access.Level_ROOT {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Service")
	}

	for _, group := range service.GetInstancesGroups() {
		groupController := s.ctrl.IGController()
		instancesController := groupController.Instances()
		if err := groupController.SetStatus(ctx, group, statuspb.NoCloudStatus_UP); err != nil {
			return nil, err
		}
		for _, inst := range group.GetInstances() {
			if inst.GetStatus() == statuspb.NoCloudStatus_DEL {
				continue
			}
			if err := instancesController.SetStatus(ctx, inst, statuspb.NoCloudStatus_UP); err != nil {
				return nil, err
			}
		}
	}

	event := elpb.Event{
		Entity:    schema.SERVICES_COL,
		Uuid:      service.GetUuid(),
		Scope:     "database",
		Action:    "unsuspend",
		Requestor: requestor,
		Ts:        time.Now().Unix(),
		Snapshot: &elpb.Snapshot{
			Diff: "",
		},
	}

	if err = s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_UP); err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		event.Rc = 1
		nocloud.Log(log, &event)
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	event.Rc = 0
	nocloud.Log(log, &event)

	return connect.NewResponse(&pb.UnsuspendResponse{}), nil
}

func (s *ServicesServer) Down(ctx context.Context, _request *connect.Request[pb.DownRequest]) (*connect.Response[pb.DownResponse], error) {
	log := s.log.Named("Down")
	request := _request.Msg
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Request received", zap.Any("request", request), zap.String("requestor", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not found")
	}
	log.Debug("Found Service", zap.Any("service", service))

	if service.GetAccess().GetLevel() < access.Level_MGMT {
		return nil, status.Error(codes.PermissionDenied, "Not enough access rights to Service")
	}

	if service.GetStatus() == statuspb.NoCloudStatus_SUS {
		return nil, status.Error(codes.PermissionDenied, "Can't undeploy suspended service")
	}

	contexts := make(map[string]*InstancesGroupDriverContext)

	for _, group := range service.GetInstancesGroups() {
		if group.Sp == nil || group.GetSp() == "" {
			log.Debug("Group is unprovisioned, skipping", zap.String("group", group.GetUuid()))
			continue
		}

		sp, err := s.sp_ctrl.Get(ctx, group.GetSp())
		if err != nil {
			log.Error("Error getting ServiceProvider", zap.Error(err), zap.String("id", group.GetSp()))
			return nil, status.Errorf(codes.InvalidArgument, "Error getting ServiceProvider(%s)", group.GetSp())
		}

		groupType := group.GetType()
		client, ok := s.drivers[groupType]
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Driver of type '%s' not registered", groupType)
		}

		contexts[group.GetUuid()] = &InstancesGroupDriverContext{sp, &client}
	}

	err = s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_PROC)
	if err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	for i, group := range service.GetInstancesGroups() {
		c, ok := contexts[group.GetUuid()]
		if !ok {
			log.Debug("Instance Group has no context, i.e. provision", zap.String("group", group.GetUuid()), zap.String("service", service.GetUuid()))
			continue
		}
		client := *c.client
		sp := c.sp

		group.Status = statuspb.NoCloudStatus_INIT

		res, err := client.Down(ctx, &driverpb.DownRequest{Group: group, ServicesProvider: sp.ServicesProvider})
		if err != nil {
			log.Error("Error undeploying group", zap.Any("service_provider", sp), zap.Any("group", group), zap.Error(err))
			continue
		}

		err = s.ctrl.IGController().SetStatus(ctx, group, statuspb.NoCloudStatus_INIT)
		if err != nil {
			log.Error("Error updating InstancesGroup", zap.Error(err), zap.Any("IG", group))
		}

		group := res.GetGroup()
		// err = s.ctrl.Unprovide(ctx, group.GetUuid())
		// if err != nil {
		// 	log.Error("Error unlinking group from ServiceProvider", zap.Any("service_provider", sp.GetUuid()), zap.Any("group", group), zap.Error(err))
		// 	continue
		// }
		service.InstancesGroups[i] = group
	}

	event := elpb.Event{
		Entity:    schema.SERVICES_COL,
		Uuid:      service.GetUuid(),
		Scope:     "database",
		Action:    "down",
		Requestor: requestor,
		Ts:        time.Now().Unix(),
		Snapshot: &elpb.Snapshot{
			Diff: "",
		},
	}

	err = s.ctrl.SetStatus(ctx, service, statuspb.NoCloudStatus_INIT)
	if err != nil {
		log.Error("Error updating Service", zap.Error(err), zap.Any("service", service))
		event.Rc = 1
		nocloud.Log(log, &event)
		return nil, status.Error(codes.Internal, "Error storing updates")
	}

	event.Rc = 0
	nocloud.Log(log, &event)

	return connect.NewResponse(&pb.DownResponse{}), nil
}

func (s *ServicesServer) Get(ctx context.Context, _request *connect.Request[pb.GetRequest]) (res *connect.Response[pb.Service], err error) {
	log := s.log.Named("Get")
	request := _request.Msg
	log.Debug("Request received", zap.Any("request", request))

	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Requestor", zap.String("id", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service from DB", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not Found in DB")
	}

	if service.GetAccess().GetLevel() < access.Level_MGMT {
		return nil, status.Error(codes.PermissionDenied, "Access denied")
	}

	conv := graph.NewConverter(_request.Header(), s.cur_ctrl)
	for _, group := range service.GetInstancesGroups() {
		for _, instance := range group.GetInstances() {
			if instance == nil {
				continue
			}
			var oneTime bool
			instance.Period, _ = s.instances.GetInstancePeriod(instance)
			if instance.Period != nil && *instance.Period == 0 {
				oneTime = true
			}
			instance.Estimate, _ = s.instances.CalculateInstanceEstimatePrice(instance, oneTime)
			conv.ConvertObjectPrices(instance)
		}
	}

	resp := connect.NewResponse(service)
	conv.SetResponseHeader(resp.Header())
	return graph.HandleConvertionError(resp, conv)
}

func (s *ServicesServer) List(ctx context.Context, _request *connect.Request[pb.ListRequest]) (response *connect.Response[pb.Services], err error) {
	log := s.log.Named("List")
	request := _request.Msg
	log.Debug("Request received", zap.String("namespace", request.GetNamespace()), zap.Bool("show_deleted", request.GetShowDeleted()))

	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Requestor", zap.String("id", requestor))

	r, err := s.ctrl.List(ctx, requestor, request)
	if err != nil {
		log.Debug("Error reading Services from DB", zap.Error(err))
		return nil, status.Error(codes.Internal, "Error reading Services from DB")
	}

	conv := graph.NewConverter(_request.Header(), s.cur_ctrl)
	wg := &sync.WaitGroup{}
	for _, service := range r.Result {
		service := service
		if service == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, group := range service.GetInstancesGroups() {
				for _, instance := range group.GetInstances() {
					if instance == nil {
						continue
					}
					var oneTime bool
					instance.Period, _ = s.instances.GetInstancePeriod(instance)
					if instance.Period != nil && *instance.Period == 0 {
						oneTime = true
					}
					instance.Estimate, _ = s.instances.CalculateInstanceEstimatePrice(instance, oneTime)
					conv.ConvertObjectPrices(instance)
				}
			}
		}()
	}
	wg.Wait()

	resp := connect.NewResponse(&pb.Services{
		Pool: r.Result, Count: int64(r.Count),
	})
	conv.SetResponseHeader(resp.Header())
	return graph.HandleConvertionError(resp, conv)
}

func (s *ServicesServer) Delete(ctx context.Context, _request *connect.Request[pb.DeleteRequest]) (response *connect.Response[pb.DeleteResponse], err error) {
	log := s.log.Named("Delete")
	request := _request.Msg
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)
	log.Debug("Request received", zap.Any("request", request), zap.String("requestor", requestor))

	service, err := s.ctrl.Get(ctx, requestor, request.GetUuid())
	if err != nil {
		log.Debug("Error getting Service from DB", zap.Error(err))
		return nil, status.Error(codes.NotFound, "Service not Found in DB")
	}

	if service.GetAccess().GetLevel() < access.Level_ADMIN {
		return nil, status.Error(codes.PermissionDenied, "Access denied")
	}

	err = s.ctrl.Delete(ctx, service)
	if err != nil {
		log.Error("Error Deleting Service", zap.Error(err))
		return connect.NewResponse(&pb.DeleteResponse{
			Result: false,
			Error:  err.Error(),
		}), nil
	}

	return connect.NewResponse(&pb.DeleteResponse{Result: true}), nil
}

func (s *ServicesServer) Stream(ctx context.Context, _req *connect.Request[pb.StreamRequest], srv *connect.ServerStream[spb.ObjectState]) error {
	log := s.log.Named("stream")
	req := _req.Msg
	log.Debug("Request received", zap.Any("req", req))
	requestor := ctx.Value(nocloud.NoCloudAccount).(string)

	if service, err := s.ctrl.Get(ctx, requestor, req.GetUuid()); err != nil || service.GetAccess().GetLevel() < access.Level_READ {
		log.Warn("Failed access check", zap.String("uuid", req.GetUuid()))
		return errors.New("failed access check")
	}

	uuids, err := s.ctrl.GetServiceInstancesUuids(req.GetUuid())
	if err != nil {
		log.Error("Couldn't find service", zap.Any("uuid", req.GetUuid()), zap.Error(err))
		return err
	}

	topics := make([]string, len(uuids))
	for i, id := range uuids {
		topics[i] = "instance/" + id
	}
	s.log.Debug("topics", zap.Any("topics", topics))

	reconnections := 0
retry:
	messages := make(chan interface{}, 10)
	s.ps.AddSub(messages, topics...)
	defer unsub(s.ps, messages)

	for {
		select {
		case <-ctx.Done():
			log.Debug("Context is cancelled. Connection was probably closed by the client")
			return nil
		case msg, ok := <-messages:
			if !ok {
				if reconnections > 5 {
					log.Error("Too many reconnections. Closing stream")
					return fmt.Errorf("internal channel closed")
				}
				log.Warn("Messages pubsub channel is closed. Trying to resubscribe...")
				reconnections++
				goto retry
			}
			state := msg.(*spb.ObjectState)
			log.Debug("state", zap.Any("state", state))
			err := srv.Send(state)
			if err != nil {
				log.Warn("Unable to send message", zap.Error(err))
				return nil
			}
		}
	}
}

func unsub[T chan any](ps *pubsub.PubSub, ch chan any) {
	go ps.Unsub(ch)

	for range ch {
	}
}
