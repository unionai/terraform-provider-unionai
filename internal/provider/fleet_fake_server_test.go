package provider

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type fakeFleetServer struct {
	fleet.UnimplementedFleetServiceServer

	mu      sync.Mutex
	targets map[string]*fakeFleetTarget
	reads   []*fleet.GetDeploymentValuesRequest
	writes  []*fleet.UpdateDeploymentValuesRequest
}

type fakeFleetTarget struct {
	chartDefaults fleetYAMLDocument
	generated     fleetYAMLDocument
	latest        uint64
	revisions     map[uint64]*fleet.DeploymentRevision

	embeddedTemplates bool
	permissionError   string
	entitlementError  string
	beforeUpdate      func(*fakeFleetTarget)
	nextUpdateError   error
	nextRenderFailure *fleet.ValuesRenderStatus
	nextGenerated     *fleetYAMLDocument
}

func (target *fakeFleetTarget) record(revision *fleet.DeploymentRevision) {
	target.latest = revision.GetRevision()
	target.revisions[target.latest] = proto.CloneOf(revision)
}

func (target *fakeFleetTarget) current() *fleet.DeploymentRevision {
	return proto.CloneOf(target.revisions[target.latest])
}

func (s *fakeFleetServer) target(key string) (*fakeFleetTarget, error) {
	target, ok := s.targets[key]
	switch {
	case !ok:
		return nil, status.Errorf(codes.NotFound, "no Fleet deployment for %s", key)
	case target.permissionError != "":
		return nil, status.Error(codes.PermissionDenied, target.permissionError)
	default:
		return target, nil
	}
}

func (s *fakeFleetServer) GetDeploymentValues(_ context.Context, req *fleet.GetDeploymentValuesRequest) (*fleet.GetDeploymentValuesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, proto.CloneOf(req))
	target, err := s.target(fleetDeploymentID(req.GetClusterId()))
	if err != nil {
		return nil, err
	}
	view := req.GetView()
	if view == fleet.ValuesView_VALUES_VIEW_UNSPECIFIED {
		view = fleet.ValuesView_VALUES_VIEW_FLEET_VALUES
	}
	if target.embeddedTemplates && view == fleet.ValuesView_VALUES_VIEW_FULL_VALUES {
		return nil, status.Error(codes.Unimplemented, "the full values view needs stored templates")
	}
	revision := target.current()
	if revision == nil {
		return nil, status.Error(codes.FailedPrecondition, "deployment values are not initialized")
	}
	if view == fleet.ValuesView_VALUES_VIEW_FULL_VALUES && revision.GetValuesYaml() != "" {
		projected, err := target.valuesInView(revision, view)
		if err != nil {
			return nil, err
		}
		revision.ValuesYaml, revision.ValuesFingerprint = string(projected.YAML), projected.Fingerprint
	}
	return &fleet.GetDeploymentValuesResponse{Revision: revision, View: view, UserEditPaths: fleetUserEditPaths(revision)}, nil
}

func (s *fakeFleetServer) UpdateDeploymentValues(_ context.Context, req *fleet.UpdateDeploymentValuesRequest) (*fleet.UpdateDeploymentValuesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, proto.CloneOf(req))
	target, err := s.target(fleetDeploymentID(req.GetClusterId()))
	if err != nil {
		return nil, err
	}
	if hook := target.beforeUpdate; hook != nil {
		target.beforeUpdate = nil
		hook(target)
	}
	if err := target.nextUpdateError; err != nil {
		target.nextUpdateError = nil
		return nil, err
	}
	if target.embeddedTemplates && req.GetChange() != nil {
		return nil, status.Error(codes.Unimplemented, "change needs stored templates; send values_yaml")
	}
	prior := target.current()
	switch {
	case prior == nil:
		return nil, status.Error(codes.FailedPrecondition, "deployment values are not initialized")
	case prior.GetRevision() != req.GetExpectedRevision():
		return nil, status.Errorf(codes.FailedPrecondition, "deployment values have moved on from revision %d", req.GetExpectedRevision())
	}
	var next *fleet.DeploymentRevision
	if edits := req.GetEdits(); edits != nil {
		next, err = target.updateEdits(prior, edits.GetEdits())
	} else {
		view, submitted := fleet.ValuesView_VALUES_VIEW_FLEET_VALUES, req.GetValuesYaml()
		if document := req.GetDocument(); document != nil {
			view, submitted = document.GetView(), document.GetValuesYaml()
		}
		next, err = target.updateDocument(prior, view, submitted)
	}
	if err != nil {
		return nil, err
	}
	if next.GetRevision() != prior.GetRevision() {
		target.record(next)
	}
	return &fleet.UpdateDeploymentValuesResponse{Revision: next}, nil
}

func (target *fakeFleetTarget) valuesInView(revision *fleet.DeploymentRevision, view fleet.ValuesView) (fleetYAMLDocument, error) {
	current, err := canonicalizeValuesDocument([]byte(revision.GetValuesYaml()))
	if err != nil || view != fleet.ValuesView_VALUES_VIEW_FULL_VALUES {
		return current, err
	}
	return mergeFakeFleetDocuments(target.chartDefaults, current)
}

func (target *fakeFleetTarget) updateDocument(prior *fleet.DeploymentRevision, view fleet.ValuesView, raw string) (*fleet.DeploymentRevision, error) {
	submitted, err := canonicalizeValuesDocument([]byte(raw))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "values_yaml: %v", err)
	}
	if prior.GetValuesYaml() == "" {
		return nil, status.Error(codes.FailedPrecondition, "the expected revision has no rendered values to compare a document with; send edits instead")
	}
	base, err := target.valuesInView(prior, view)
	if err != nil {
		return nil, err
	}
	changes, err := diffFakeFleetDocuments(base, submitted)
	if err != nil {
		return nil, err
	}
	if target.entitlementError != "" && len(changes) != 0 {
		return nil, status.Error(codes.PermissionDenied, target.entitlementError)
	}
	return target.composeRevision(prior, changes, nil, proto.String(raw))
}

func (target *fakeFleetTarget) updateEdits(prior *fleet.DeploymentRevision, edits []*fleet.ValuesEdit) (*fleet.DeploymentRevision, error) {
	changes, resets, err := validateFakeFleetEdits(edits)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if target.entitlementError != "" && fakeFleetChangingEdits(prior, changes) {
		return nil, status.Error(codes.PermissionDenied, target.entitlementError)
	}
	return target.composeRevision(prior, changes, resets, nil)
}

func (target *fakeFleetTarget) composeRevision(prior *fleet.DeploymentRevision, changes []*fleet.ValuesEdit, resets [][]string, submitted *string) (*fleet.DeploymentRevision, error) {
	edits := mergeFakeFleetEdits(prior.GetUserEdits(), changes, resets)
	intent, err := fakeFleetIntentFingerprint(edits)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	next := &fleet.DeploymentRevision{
		ClusterId:           prior.GetClusterId(),
		Revision:            prior.GetRevision() + 1,
		PreviousRevision:    proto.Uint64(prior.GetRevision()),
		Cause:               fleet.DeploymentRevisionCause_DEPLOYMENT_REVISION_CAUSE_USER_UPDATE,
		Chart:               prior.GetChart(),
		State:               fleet.DeploymentRevisionState_DEPLOYMENT_REVISION_STATE_PENDING,
		LifecycleMessage:    "deployment values saved",
		SubmittedValuesYaml: submitted,
		UserEdits:           edits,
		IntentFingerprint:   intent,
	}
	if intent == prior.GetIntentFingerprint() {
		next.Cause = fleet.DeploymentRevisionCause_DEPLOYMENT_REVISION_CAUSE_SOURCE_REFRESH
	}
	if injected := target.nextRenderFailure; injected != nil {
		target.nextRenderFailure = nil
		next.ValuesRender = injected
		next.State = fleet.DeploymentRevisionState_DEPLOYMENT_REVISION_STATE_FAILED
		next.LifecycleMessage = injected.GetMessage()
		return next, nil
	}
	if generated := target.nextGenerated; generated != nil {
		target.nextGenerated = nil
		target.generated = *generated
	}
	rendered, err := applyFakeFleetEdits(target.generated, edits)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if rendered.Fingerprint == prior.GetValuesFingerprint() && intent == prior.GetIntentFingerprint() &&
		prior.GetValuesRender().GetState() == fleet.ValuesRenderState_VALUES_RENDER_STATE_SUCCESS {
		return prior, nil
	}
	next.ValuesRender = &fleet.ValuesRenderStatus{State: fleet.ValuesRenderState_VALUES_RENDER_STATE_SUCCESS}
	next.ValuesYaml, next.ValuesFingerprint = string(rendered.YAML), rendered.Fingerprint
	return next, nil
}

func (s *fakeFleetServer) changeTarget(t *testing.T, key string, change func(*fakeFleetTarget)) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	target, ok := s.targets[key]
	if !ok {
		t.Fatalf("no fake Fleet target for %s", key)
	}
	change(target)
}

func (s *fakeFleetServer) snapshot(key string) *fleet.DeploymentRevision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if target, ok := s.targets[key]; ok {
		return target.current()
	}
	return nil
}

func (s *fakeFleetServer) removeTarget(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.targets, key)
}

func (s *fakeFleetServer) requests() ([]*fleet.GetDeploymentValuesRequest, []*fleet.UpdateDeploymentValuesRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := make([]*fleet.GetDeploymentValuesRequest, 0, len(s.reads))
	for _, read := range s.reads {
		reads = append(reads, proto.CloneOf(read))
	}
	writes := make([]*fleet.UpdateDeploymentValuesRequest, 0, len(s.writes))
	for _, write := range s.writes {
		writes = append(writes, proto.CloneOf(write))
	}
	return reads, writes
}

type fleetTestProvider struct {
	UnionaiProvider
	fleetContext *providerContext
	resources    []func() resource.Resource
	dataSources  []func() datasource.DataSource
}

func (p *fleetTestProvider) Configure(_ context.Context, _ provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	resp.ResourceData = p.fleetContext
	resp.DataSourceData = p.fleetContext
}

func (p *fleetTestProvider) Resources(context.Context) []func() resource.Resource {
	return p.resources
}

func (p *fleetTestProvider) DataSources(context.Context) []func() datasource.DataSource {
	return p.dataSources
}

const fakeFleetBaseYAML = "feature: true\nreplicas: 16\nsettings:\n  mode: null\n"

func startFakeFleet(t *testing.T, allowedOrgs ...string) (*fakeFleetServer, *fleetTestProvider) {
	t.Helper()
	generated := mustFleetDocument(t, fakeFleetBaseYAML)
	defaults := mustFleetDocument(t, "settings:\n  chartOnly: true\n")
	fake := &fakeFleetServer{targets: make(map[string]*fakeFleetTarget)}
	emptyIntent, err := fakeFleetIntentFingerprint(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"acme", "other"} {
		target := &fakeFleetTarget{chartDefaults: defaults, generated: generated, revisions: make(map[uint64]*fleet.DeploymentRevision)}
		target.record(&fleet.DeploymentRevision{
			ClusterId:         fleetClusterID(org, "prod"),
			Revision:          1,
			Chart:             &fleet.Chart{ChartId: "test-chart-id", ChartName: "union", Version: "1.2.3"},
			State:             fleet.DeploymentRevisionState_DEPLOYMENT_REVISION_STATE_APPLIED,
			ValuesRender:      &fleet.ValuesRenderStatus{State: fleet.ValuesRenderState_VALUES_RENDER_STATE_SUCCESS},
			ValuesYaml:        string(generated.YAML),
			ValuesFingerprint: generated.Fingerprint,
			IntentFingerprint: emptyIntent,
		})
		fake.targets[org+"/prod"] = target
	}
	fake.targets["acme/uninit"] = &fakeFleetTarget{}

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	fleet.RegisterFleetServiceServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///fake-fleet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial fake Fleet service: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	p := &fleetTestProvider{
		UnionaiProvider: UnionaiProvider{version: "test"},
		fleetContext:    &providerContext{conn: conn, org: "acme", allowedOrgs: allowedOrgs},
	}
	return fake, p
}

func newFleetTestServer(t *testing.T, allowedOrgs ...string) (*fakeFleetServer, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()
	requireTerraform(t)
	fake, p := startFakeFleet(t, allowedOrgs...)
	p.resources = []func() resource.Resource{NewDeploymentValuesResource}
	return fake, map[string]func() (tfprotov6.ProviderServer, error){"unionai": providerserver.NewProtocol6WithError(p)}
}

func mustFleetDocument(t *testing.T, raw string) fleetYAMLDocument {
	t.Helper()
	document, err := canonicalizeValuesDocument([]byte(raw))
	if err != nil {
		t.Fatalf("canonicalize fake Fleet values: %v", err)
	}
	return document
}
