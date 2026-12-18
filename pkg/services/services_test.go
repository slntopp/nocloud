package services

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/arangodb/go-driver"
	accesspb "github.com/slntopp/nocloud-proto/access"
	bpb "github.com/slntopp/nocloud-proto/billing"
	driverpb "github.com/slntopp/nocloud-proto/drivers/instance/vanilla"
	proto "github.com/slntopp/nocloud-proto/instances"
	pb "github.com/slntopp/nocloud-proto/services"
	cc "github.com/slntopp/nocloud-proto/services/servicesconnect"
	sppb "github.com/slntopp/nocloud-proto/services_providers"
	stpb "github.com/slntopp/nocloud-proto/settings"
	statespb "github.com/slntopp/nocloud-proto/states"
	statuspb "github.com/slntopp/nocloud-proto/statuses"
	"github.com/slntopp/nocloud/pkg/graph"
	"github.com/slntopp/nocloud/pkg/nocloud"
	"github.com/slntopp/nocloud/pkg/nocloud/schema"
	sc "github.com/slntopp/nocloud/pkg/settings/client"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	gproto "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	testAccount = "customer"
	testService = "srv"
	// What a stopped driver container looks like to the gRPC client
	downMessage = "name resolver error: lookup driver-scanner on 127.0.0.11:53: no such host"
)

// fakeDriver answers TestInstancesGroupConfig with test and remembers the groups it was asked about.
type fakeDriver struct {
	driverpb.DriverServiceClient
	test  func(ctx context.Context) (*proto.TestInstancesGroupConfigResponse, error)
	asked []string
}

func (d *fakeDriver) TestInstancesGroupConfig(ctx context.Context, in *proto.TestInstancesGroupConfigRequest, _ ...grpc.CallOption) (*proto.TestInstancesGroupConfigResponse, error) {
	d.asked = append(d.asked, in.GetGroup().GetTitle())
	return d.test(ctx)
}

func driverAccepts() *fakeDriver {
	return &fakeDriver{test: func(context.Context) (*proto.TestInstancesGroupConfigResponse, error) {
		return &proto.TestInstancesGroupConfigResponse{Result: true}, nil
	}}
}

func driverRefuses(reason string) *fakeDriver {
	return &fakeDriver{test: func(context.Context) (*proto.TestInstancesGroupConfigResponse, error) {
		return &proto.TestInstancesGroupConfigResponse{
			Errors: []*proto.TestInstancesGroupConfigError{{Error: reason}},
		}, nil
	}}
}

func driverIsDown() *fakeDriver {
	return &fakeDriver{test: func(context.Context) (*proto.TestInstancesGroupConfigResponse, error) {
		return nil, status.Error(codes.Unavailable, downMessage)
	}}
}

type fakeSettings struct{ stpb.SettingsServiceClient }

func (fakeSettings) Get(context.Context, *stpb.GetRequest, ...grpc.CallOption) (*structpb.Struct, error) {
	return nil, errors.New("no settings service in tests")
}

func (fakeSettings) Put(context.Context, *stpb.PutRequest, ...grpc.CallOption) (*stpb.PutResponse, error) {
	return &stpb.PutResponse{}, nil
}

type fakeBilling struct{ bpb.BillingServiceClient }

func (fakeBilling) GetPlan(_ context.Context, in *bpb.Plan, _ ...grpc.CallOption) (*bpb.Plan, error) {
	return in, nil
}

// fakeInstances passes the billing plan checks of the config test.
type fakeInstances struct{ graph.InstancesController }

func (fakeInstances) Get(context.Context, string) (*graph.Instance, error) {
	return nil, errors.New("not found")
}

func (fakeInstances) CheckEdgeExist(context.Context, string, *proto.Instance) error { return nil }

func (fakeInstances) ValidateBillingPlan(context.Context, string, *proto.Instance) error { return nil }

// The graph controllers are faked by hand: the generated mocks are behind their interfaces.

// fakeServices reads the harness's stored service and records what is written.
type fakeServices struct {
	graph.ServicesController
	h *harness
}

func (f fakeServices) IGController() graph.InstancesGroupsController { return fakeGroups{} }

func (f fakeServices) Get(_ context.Context, acc, key string) (*pb.Service, error) {
	if f.h.stored == nil || key != testService {
		return nil, errors.New("not found")
	}
	return gproto.Clone(f.h.stored).(*pb.Service), nil
}

func (f fakeServices) Update(_ context.Context, service *pb.Service, _ bool) error {
	f.h.saved = service
	return nil
}

func (f fakeServices) Create(_ context.Context, service *pb.Service) (*pb.Service, error) {
	f.h.saved = service
	return service, nil
}

type fakeGroups struct {
	graph.InstancesGroupsController
}

func (fakeGroups) Instances() graph.InstancesController { return fakeInstances{} }

type fakeProviders struct {
	graph.ServicesProvidersController
}

func (fakeProviders) Get(_ context.Context, id string) (*graph.ServicesProvider, error) {
	if id == "" {
		return nil, errors.New("no provider")
	}
	return &graph.ServicesProvider{ServicesProvider: &sppb.ServicesProvider{Uuid: id}}, nil
}

type fakeNamespaces struct{ graph.NamespacesController }

func (fakeNamespaces) Get(context.Context, string) (graph.Namespace, error) {
	return graph.Namespace{}, nil
}

// fakeAccess makes testAccount a customer: admin of what is theirs, not a platform admin.
type fakeAccess struct{ graph.CommonActionsController }

func (fakeAccess) HasAccess(_ context.Context, account string, node driver.DocumentID, level accesspb.Level) bool {
	rootNamespace := driver.NewDocumentID(schema.NAMESPACES_COL, schema.ROOT_NAMESPACE_KEY)
	return account == testAccount && node != rootNamespace && level <= accesspb.Level_ADMIN
}

// fakeDB answers the "is the requestor suspended" query with no rows.
type fakeDB struct{ driver.Database }

func (fakeDB) Query(context.Context, string, map[string]interface{}) (driver.Cursor, error) {
	return fakeCursor{}, nil
}

type fakeCursor struct{ driver.Cursor }

func (fakeCursor) HasMore() bool { return false }

// harness is a ServicesServer over fakes, with the service stored as `stored` and the requestor a
// customer: admin of their own service, not a platform admin.
type harness struct {
	server  *ServicesServer
	ctx     context.Context
	stored  *pb.Service
	drivers map[string]*fakeDriver
	// saved is what reached the graph controller, nil when nothing was written
	saved *pb.Service
}

func newHarness(t *testing.T, stored *pb.Service, drivers map[string]*fakeDriver) *harness {
	t.Helper()

	var settings stpb.SettingsServiceClient = fakeSettings{}
	sc.Setup(zap.NewNop(), context.Background(), &settings)

	h := &harness{stored: stored, drivers: drivers}
	h.ctx = context.WithValue(context.Background(), nocloud.NoCloudAccount, testAccount)

	h.server = &ServicesServer{
		log: zap.NewNop(), db: fakeDB{}, ctrl: fakeServices{h: h}, sp_ctrl: fakeProviders{},
		ns_ctrl: fakeNamespaces{}, ca: fakeAccess{}, billing: fakeBilling{},
		drivers: make(map[string]driverpb.DriverServiceClient),
	}
	for typ, d := range drivers {
		h.server.RegisterDriver(typ, d)
	}
	return h
}

func (h *harness) update(service *pb.Service) error {
	_, err := h.server.Update(h.ctx, connect.NewRequest(service))
	return err
}

func str(s string) *string { return &s }

func values(t *testing.T, m map[string]any) map[string]*structpb.Value {
	t.Helper()
	s, err := structpb.NewStruct(m)
	require.NoError(t, err)
	return s.GetFields()
}

// storedService is a service as the graph controller returns it: one group of type "scanner" with
// one running instance, every server-side field filled in.
func storedService(t *testing.T) *pb.Service {
	t.Helper()
	period := int64(2592000)
	return &pb.Service{
		Uuid: testService, Title: "SRV", Version: "1", Status: statuspb.NoCloudStatus_UP, Hash: "h-srv",
		Access: &accesspb.Access{Level: accesspb.Level_ADMIN},
		InstancesGroups: []*proto.InstancesGroup{{
			Uuid: "ig-scanner", Type: "scanner", Title: "scanner group", Status: statuspb.NoCloudStatus_UP,
			Hash: "h-ig", Sp: str("sp-scanner"), Access: &accesspb.Access{Level: accesspb.Level_ADMIN},
			Config: values(t, map[string]any{"space": "a"}),
			Data:   values(t, map[string]any{"space_id": "123"}),
			Instances: []*proto.Instance{{
				Uuid: "inst-1", Title: "scan one", Status: statuspb.NoCloudStatus_UP, Hash: "h-inst",
				Config:    values(t, map[string]any{"host": "203.0.113.7", "port": 22, "auto_start": true}),
				Resources: values(t, map[string]any{"assets": 1}),
				Data:      values(t, map[string]any{"asset_id": "abc", "next_payment_date": 1800000000}),
				State:     &statespb.State{State: statespb.NoCloudState_RUNNING},
				BillingPlan: &bpb.Plan{
					Uuid: "plan-1", Title: "Scanner", Type: "scanner",
					Products: map[string]*bpb.Product{"basic": {Title: "Basic", Price: 5}},
				},
				Product: str("basic"), Created: 1700000000, Period: &period, Estimate: 5,
				Access: &accesspb.Access{Level: accesspb.Level_ADMIN},
				Addons: []string{"addon-1"},
				Meta:   &proto.InstanceMeta{Started: 1700000060},
			}},
		}},
	}
}

// asClientSends returns the service the way the customer app sends it back: through JSON, with
// every billing plan cut down to its uuid.
func asClientSends(t *testing.T, service *pb.Service) *pb.Service {
	t.Helper()
	raw, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(service)
	require.NoError(t, err)
	sent := &pb.Service{}
	require.NoError(t, protojson.Unmarshal(raw, sent))
	for _, group := range sent.GetInstancesGroups() {
		for _, inst := range group.GetInstances() {
			inst.BillingPlan = &bpb.Plan{Uuid: inst.GetBillingPlan().GetUuid()}
		}
	}
	return sent
}

func newGroup(typ string) *proto.InstancesGroup {
	return &proto.InstancesGroup{Type: typ, Title: "new " + typ + " group", Sp: str("sp-" + typ)}
}

func requireCode(t *testing.T, err error, code connect.Code) *connect.Error {
	t.Helper()
	var cerr *connect.Error
	require.ErrorAs(t, err, &cerr, "must be a connect error, or the code is lost on the wire")
	require.Equal(t, code, cerr.Code(), cerr.Message())
	return cerr
}

func TestUpdate_StoppedDriverOfAnUntouchedGroupDoesNotBlockANewGroup(t *testing.T) {
	scanner, vm := driverIsDown(), driverAccepts()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner, "vm": vm})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	require.NoError(t, h.update(request))
	require.Empty(t, scanner.asked, "the driver of an untouched group must not be asked")
	require.Equal(t, []string{"new vm group"}, vm.asked)
	require.NotNil(t, h.saved)
	require.Len(t, h.saved.GetInstancesGroups(), 2, "the untouched group is still written, or it would be deleted")
}

func TestUpdate_UntouchedGroupIsNotTestedAgain(t *testing.T) {
	scanner, vm := driverRefuses("plan is gone"), driverAccepts()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner, "vm": vm})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	require.NoError(t, h.update(request))
	require.Empty(t, scanner.asked)
	require.NotNil(t, h.saved)
}

func TestUpdate_OrderIntoAnExistingGroupAsksNoDriver(t *testing.T) {
	scanner := driverIsDown()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner})

	require.NoError(t, h.update(asClientSends(t, h.stored)))
	require.Empty(t, scanner.asked)
	require.NotNil(t, h.saved)
}

func TestUpdate_StoppedDriverOfANewGroupIsUnavailable(t *testing.T) {
	scanner, vm := driverAccepts(), driverIsDown()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner, "vm": vm})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	cerr := requireCode(t, h.update(request), connect.CodeUnavailable)
	require.Contains(t, cerr.Message(), "vm")
	require.NotContains(t, cerr.Message(), "driver-scanner", "the transport error stays in the log")
	require.NotContains(t, cerr.Message(), "127.0.0.11")
	require.Nil(t, h.saved, "unverified config must not be written")
}

func TestUpdate_StoppedDriverOfAChangedGroupIsUnavailable(t *testing.T) {
	scanner := driverIsDown()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner})

	request := asClientSends(t, h.stored)
	request.InstancesGroups[0].Instances[0].Config["host"] = structpb.NewStringValue("203.0.113.8")

	requireCode(t, h.update(request), connect.CodeUnavailable)
	require.Equal(t, []string{"scanner group"}, scanner.asked)
	require.Nil(t, h.saved)
}

func TestUpdate_RefusedConfigOfAChangedGroupIsInvalidArgument(t *testing.T) {
	scanner := driverRefuses("host is not reachable")
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner})

	request := asClientSends(t, h.stored)
	request.InstancesGroups[0].Instances[0].Config["host"] = structpb.NewStringValue("203.0.113.8")

	cerr := requireCode(t, h.update(request), connect.CodeInvalidArgument)
	require.Contains(t, cerr.Message(), "host is not reachable")
	require.False(t, strings.HasPrefix(cerr.Message(), "rpc error"))
	require.Nil(t, h.saved)
}

func TestUpdate_RefusedConfigWinsOverAStoppedDriver(t *testing.T) {
	vm, hosting := driverRefuses("no such template"), driverIsDown()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{
		"scanner": driverAccepts(), "vm": vm, "hosting": hosting,
	})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"), newGroup("hosting"))

	cerr := requireCode(t, h.update(request), connect.CodeInvalidArgument)
	require.Contains(t, cerr.Message(), "no such template")
	require.Contains(t, cerr.Message(), "Driver of type 'hosting' is not available")
	require.Nil(t, h.saved)
}

func TestUpdate_ErrorOfTheDriverItselfIsNotUnavailable(t *testing.T) {
	vm := &fakeDriver{test: func(context.Context) (*proto.TestInstancesGroupConfigResponse, error) {
		return nil, status.Error(codes.Internal, "template lookup failed")
	}}
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": driverAccepts(), "vm": vm})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	requireCode(t, h.update(request), connect.CodeInvalidArgument)
	require.Nil(t, h.saved)
}

func TestUpdate_DriverThatNeverAnswersIsUnavailable(t *testing.T) {
	previous := driverTestTimeout
	driverTestTimeout = 20 * time.Millisecond
	t.Cleanup(func() { driverTestTimeout = previous })

	vm := &fakeDriver{test: func(ctx context.Context) (*proto.TestInstancesGroupConfigResponse, error) {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}}
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": driverAccepts(), "vm": vm})

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	requireCode(t, h.update(request), connect.CodeUnavailable)
	require.Nil(t, h.saved)
}

func TestUpdate_NoAccessAsksNoDriver(t *testing.T) {
	vm := driverAccepts()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": driverAccepts(), "vm": vm})
	h.ctx = context.WithValue(context.Background(), nocloud.NoCloudAccount, "someone-else")

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))

	require.Equal(t, codes.PermissionDenied, status.Code(h.update(request)))
	require.Empty(t, vm.asked)
	require.Nil(t, h.saved)
}

func TestCreate_TestsEveryGroup(t *testing.T) {
	scanner, vm := driverAccepts(), driverIsDown()
	h := newHarness(t, nil, map[string]*fakeDriver{"scanner": scanner, "vm": vm})

	service := &pb.Service{Title: "SRV", Version: "1", InstancesGroups: []*proto.InstancesGroup{
		newGroup("scanner"), newGroup("vm"),
	}}
	_, err := h.server.Create(h.ctx, connect.NewRequest(&pb.CreateRequest{Namespace: "ns", Service: service}))

	requireCode(t, err, connect.CodeUnavailable)
	require.Len(t, scanner.asked, 1)
	require.Len(t, vm.asked, 1)
	require.Nil(t, h.saved)
}

func TestDoTestServiceConfig_TestsEveryGroupAndHidesTheTransportError(t *testing.T) {
	scanner := driverIsDown()
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": scanner})

	response, err := h.server.DoTestServiceConfig(h.ctx, zap.NewNop(), asClientSends(t, h.stored))

	require.NoError(t, err)
	require.False(t, response.GetResult())
	require.Len(t, scanner.asked, 1)
	require.Len(t, response.GetErrors(), 1)
	require.Equal(t, "Driver of type 'scanner' is not available", response.GetErrors()[0].GetError())
}

func TestSameGroup(t *testing.T) {
	stored := storedService(t).GetInstancesGroups()[0]
	deleted := &proto.Instance{Uuid: "inst-gone", Title: "old", Status: statuspb.NoCloudStatus_DEL}

	cases := []struct {
		name   string
		stored *proto.InstancesGroup
		change func(g *proto.InstancesGroup)
		same   bool
	}{
		{name: "sent back as it was read", change: func(*proto.InstancesGroup) {}, same: true},
		{name: "server-owned fields differ", same: true, change: func(g *proto.InstancesGroup) {
			g.Status, g.Hash, g.Access, g.Data = statuspb.NoCloudStatus_INIT, "", nil, nil
			inst := g.Instances[0]
			inst.Status, inst.Hash, inst.Access, inst.State = statuspb.NoCloudStatus_INIT, "", nil, nil
			inst.Period, inst.Estimate = nil, 42
		}},
		{name: "sp left out or different", same: true, change: func(g *proto.InstancesGroup) { g.Sp = nil }},
		{name: "product left out", same: true, change: func(g *proto.InstancesGroup) { g.Instances[0].Product = nil }},
		{name: "deleted instance left out", same: true,
			stored: withInstance(stored, deleted), change: func(*proto.InstancesGroup) {}},
		{name: "deleted instance sent with other content", same: true,
			stored: withInstance(stored, deleted),
			change: func(g *proto.InstancesGroup) {
				g.Instances = append(g.Instances, &proto.Instance{Uuid: "inst-gone", Title: "renamed"})
			}},

		{name: "title", change: func(g *proto.InstancesGroup) { g.Title = "renamed" }},
		{name: "type", change: func(g *proto.InstancesGroup) { g.Type = "vm" }},
		{name: "group config", change: func(g *proto.InstancesGroup) { g.Config["space"] = structpb.NewStringValue("b") }},
		{name: "group config key removed", change: func(g *proto.InstancesGroup) { delete(g.Config, "space") }},
		{name: "group resources", change: func(g *proto.InstancesGroup) {
			g.Resources = map[string]*structpb.Value{"ips_public": structpb.NewNumberValue(1)}
		}},
		{name: "new instance", change: func(g *proto.InstancesGroup) {
			g.Instances = append(g.Instances, &proto.Instance{Title: "scan two"})
		}},
		{name: "instance with an unknown uuid", change: func(g *proto.InstancesGroup) { g.Instances[0].Uuid = "other" }},
		{name: "instance removed", change: func(g *proto.InstancesGroup) { g.Instances = nil }},
		{name: "instance title", change: func(g *proto.InstancesGroup) { g.Instances[0].Title = "renamed" }},
		{name: "instance config", change: func(g *proto.InstancesGroup) {
			g.Instances[0].Config["port"] = structpb.NewNumberValue(2222)
		}},
		{name: "instance resources", change: func(g *proto.InstancesGroup) {
			g.Instances[0].Resources["assets"] = structpb.NewNumberValue(2)
		}},
		{name: "instance data", change: func(g *proto.InstancesGroup) {
			g.Instances[0].Data["asset_id"] = structpb.NewStringValue("xyz")
		}},
		{name: "product", change: func(g *proto.InstancesGroup) { g.Instances[0].Product = str("pro") }},
		{name: "billing plan", change: func(g *proto.InstancesGroup) { g.Instances[0].BillingPlan.Uuid = "plan-2" }},
		{name: "billing plan left out", change: func(g *proto.InstancesGroup) { g.Instances[0].BillingPlan = nil }},
		{name: "addons", change: func(g *proto.InstancesGroup) { g.Instances[0].Addons = nil }},
		{name: "meta", change: func(g *proto.InstancesGroup) {
			renew := true
			g.Instances[0].Meta.AutoRenew = &renew
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.stored
			if base == nil {
				base = stored
			}
			sent := asClientSends(t, &pb.Service{InstancesGroups: []*proto.InstancesGroup{base}}).GetInstancesGroups()[0]
			// the stored copy has deleted instances; the app's list of a service does not
			kept := sent.Instances[:0]
			for _, inst := range sent.Instances {
				if inst.GetStatus() != statuspb.NoCloudStatus_DEL {
					kept = append(kept, inst)
				}
			}
			sent.Instances = kept
			tc.change(sent)
			require.Equal(t, tc.same, sameGroup(sent, base))
		})
	}
}

func withInstance(group *proto.InstancesGroup, inst *proto.Instance) *proto.InstancesGroup {
	g := gproto.Clone(group).(*proto.InstancesGroup)
	g.Instances = append(g.Instances, inst)
	return g
}

// The REST gateway and the admin UI reach this server over gRPC, where the code travels in the
// grpc-status trailer: a plain gRPC status error would arrive there as Unknown.
func TestUpdate_ErrorCodeReachesAGRPCClient(t *testing.T) {
	h := newHarness(t, storedService(t), map[string]*fakeDriver{"scanner": driverAccepts(), "vm": driverIsDown()})

	asCustomer := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return next(context.WithValue(ctx, nocloud.NoCloudAccount, testAccount), req)
		}
	})
	_, handler := cc.NewServicesServiceHandler(h.server, connect.WithInterceptors(asCustomer))
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := cc.NewServicesServiceClient(srv.Client(), srv.URL, connect.WithGRPC())

	request := asClientSends(t, h.stored)
	request.InstancesGroups = append(request.InstancesGroups, newGroup("vm"))
	_, err := client.Update(context.Background(), connect.NewRequest(request))

	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Nil(t, h.saved)
}
