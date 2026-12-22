package provider

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/unionai/cloud/gen/pb-go/cluster"
	"github.com/unionai/cloud/gen/pb-go/clusterpool"
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/queue"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const clusterPoolTestAddress = "unionai_cluster_pool.test"

// fakeClusterPoolServer implements the cluster pool RPCs the resource uses the way the control
// plane behaves: it acts on the caller's organization whatever the request names, a deleted pool
// reads as NotFound but keeps its name, a pool with live members cannot be deleted, and Update
// replaces the whole config.
type fakeClusterPoolServer struct {
	clusterpool.UnimplementedClusterPoolServiceServer
	cluster.UnimplementedClusterServiceServer
	queue.UnimplementedQueueServiceServer

	mu sync.Mutex
	// callerOrg is the organization the API key acts in.
	callerOrg string
	pools     map[string]*fakeClusterPoolRecord
	// getFailures makes the next Get calls fail with Unavailable.
	getFailures int
	// listErr, when set, is returned by ListClusters.
	listErr error
	// onDelete runs at the start of every Delete, with the lock held.
	onDelete func(attempt int)
	attempts int
	creates  int
	updates  int
	deletes  int
}

type fakeClusterPoolRecord struct {
	config *common.ClusterPoolConfig
	// clusters and queues are the live members, by name.
	clusters map[string]cluster.ClusterState
	queues   map[string]queue.QueueState
	deleted  bool
}

func (s *fakeClusterPoolServer) toProto(name string, record *fakeClusterPoolRecord) *clusterpool.ClusterPool {
	pool := &clusterpool.ClusterPool{Id: &common.ClusterPoolIdentifier{Organization: s.callerOrg, Name: name}}
	if record.config != nil {
		pool.Config = proto.Clone(record.config).(*common.ClusterPoolConfig)
	}
	return pool
}

func (s *fakeClusterPoolServer) live(name string) (*fakeClusterPoolRecord, error) {
	record, found := s.pools[name]
	if !found || record.deleted {
		return nil, status.Errorf(codes.NotFound, "missing cluster pool %s/%s", s.callerOrg, name)
	}
	return record, nil
}

func (s *fakeClusterPoolServer) Create(ctx context.Context, req *clusterpool.CreateRequest) (*clusterpool.CreateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := req.GetClusterPool().GetId().GetName()
	if record, found := s.pools[name]; found {
		if record.deleted {
			return nil, status.Errorf(codes.AlreadyExists, "cluster pool %q is soft deleted", name)
		}
		return nil, status.Errorf(codes.AlreadyExists, "cluster pool %q already exists", name)
	}
	s.creates++
	s.pools[name] = &fakeClusterPoolRecord{config: req.GetClusterPool().GetConfig()}
	return &clusterpool.CreateResponse{}, nil
}

func (s *fakeClusterPoolServer) Update(ctx context.Context, req *clusterpool.UpdateRequest) (*clusterpool.UpdateResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, err := s.live(req.GetClusterPool().GetId().GetName())
	if err != nil {
		return nil, err
	}
	s.updates++
	record.config = req.GetClusterPool().GetConfig()
	return &clusterpool.UpdateResponse{}, nil
}

func (s *fakeClusterPoolServer) Get(ctx context.Context, req *clusterpool.GetRequest) (*clusterpool.GetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getFailures > 0 {
		s.getFailures--
		return nil, status.Error(codes.Unavailable, "control plane unavailable")
	}
	record, err := s.live(req.GetId().GetName())
	if err != nil {
		return nil, err
	}
	return &clusterpool.GetResponse{ClusterPool: s.toProto(req.GetId().GetName(), record)}, nil
}

func (s *fakeClusterPoolServer) List(ctx context.Context, req *clusterpool.ListRequest) (*clusterpool.ListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.GetRequest().GetLimit() == 0 {
		return nil, status.Error(codes.InvalidArgument, "limit is required")
	}
	resp := &clusterpool.ListResponse{}
	for name, record := range s.pools {
		if !record.deleted && len(resp.ClusterPools) < int(req.GetRequest().GetLimit()) {
			resp.ClusterPools = append(resp.ClusterPools, s.toProto(name, record))
		}
	}
	return resp, nil
}

func (s *fakeClusterPoolServer) Delete(ctx context.Context, req *clusterpool.DeleteRequest) (*clusterpool.DeleteResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.onDelete != nil {
		s.onDelete(s.attempts)
	}
	record, err := s.live(req.GetId().GetName())
	if err != nil {
		return nil, err
	}
	if members := len(record.clusters) + len(record.queues); members > 0 {
		return nil, status.Errorf(codes.FailedPrecondition, "cluster pool has %d member(s)", members)
	}
	s.deletes++
	record.deleted = true
	return &clusterpool.DeleteResponse{}, nil
}

// ListClusters and ListQueues return one member per page, in name order.
func (s *fakeClusterPoolServer) ListClusters(ctx context.Context, req *cluster.ListRequest) (*cluster.ListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var items []*cluster.Cluster
	for pool, record := range s.pools {
		for name, state := range record.clusters {
			items = append(items, &cluster.Cluster{
				Spec:        &cluster.Spec{Id: &common.ClusterIdentifier{Organization: s.callerOrg, Name: name}},
				Pool:        &common.ClusterPoolIdentifier{Organization: s.callerOrg, Name: pool},
				DrainStatus: &cluster.ClusterDrainStatus{OverallState: state},
			})
		}
	}
	slices.SortFunc(items, func(left, right *cluster.Cluster) int {
		return strings.Compare(left.GetSpec().GetId().GetName(), right.GetSpec().GetId().GetName())
	})
	page, token := onePerPage(items, req.GetRequest().GetToken())
	return &cluster.ListResponse{Clusters: page, Token: token}, nil
}

func (s *fakeClusterPoolServer) ListQueues(ctx context.Context, req *queue.ListQueuesRequest) (*queue.ListQueuesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var items []*queue.Queue
	for pool, record := range s.pools {
		for name, state := range record.queues {
			items = append(items, &queue.Queue{
				Id:     &common.QueueIdentifier{Organization: s.callerOrg, Name: name},
				Spec:   &queue.QueueSpec{ClusterPoolName: pool},
				Status: &queue.QueueStatus{State: state},
			})
		}
	}
	slices.SortFunc(items, func(left, right *queue.Queue) int {
		return strings.Compare(left.GetId().GetName(), right.GetId().GetName())
	})
	page, token := onePerPage(items, req.GetRequest().GetToken())
	return &queue.ListQueuesResponse{Queues: page, Token: token}, nil
}

func onePerPage[Item any](items []Item, token string) ([]Item, string) {
	offset, _ := strconv.Atoi(token)
	if offset >= len(items) {
		return nil, ""
	}
	return items[offset : offset+1], strconv.Itoa(offset + 1)
}

// edit changes a pool behind Terraform's back.
func (s *fakeClusterPoolServer) edit(name string, change func(record *fakeClusterPoolRecord)) func() {
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		change(s.pools[name])
	}
}

// check runs an assertion against the server's copy of a pool, which is nil if there is none.
func (s *fakeClusterPoolServer) check(name string, assert func(record *fakeClusterPoolRecord) error) resource.TestCheckFunc {
	return func(*terraform.State) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return assert(s.pools[name])
	}
}

// clusterPoolTestProvider is the real provider with Configure swapped out, so it talks to an
// in-process fake instead of a control plane.
type clusterPoolTestProvider struct {
	UnionaiProvider
	conn        *grpc.ClientConn
	allowedOrgs []string
}

func (p *clusterPoolTestProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	client := &providerContext{conn: p.conn, org: "acme", allowedOrgs: p.allowedOrgs}
	resp.ResourceData = client
	resp.DataSourceData = client
}

func (p *clusterPoolTestProvider) Resources(ctx context.Context) []func() frameworkresource.Resource {
	return []func() frameworkresource.Resource{func() frameworkresource.Resource {
		return &ClusterPoolResource{deleteTimeout: 10 * time.Second, pollInterval: 5 * time.Millisecond}
	}}
}

func (p *clusterPoolTestProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return nil
}

// newClusterPoolTestServer starts a fake with no pools whose caller acts in organization `acme`,
// which is also the provider's organization.
func newClusterPoolTestServer(t *testing.T, allowedOrgs ...string) (*fakeClusterPoolServer, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()
	requireTerraform(t)

	fake, conn := startFakeClusterPoolServer(t)
	factories := map[string]func() (tfprotov6.ProviderServer, error){
		"unionai": providerserver.NewProtocol6WithError(&clusterPoolTestProvider{UnionaiProvider: UnionaiProvider{version: "test"}, conn: conn, allowedOrgs: allowedOrgs}),
	}
	return fake, factories
}

func startFakeClusterPoolServer(t *testing.T) (*fakeClusterPoolServer, *grpc.ClientConn) {
	t.Helper()

	fake := &fakeClusterPoolServer{callerOrg: "acme", pools: map[string]*fakeClusterPoolRecord{}}

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	clusterpool.RegisterClusterPoolServiceServer(server, fake)
	cluster.RegisterClusterServiceServer(server, fake)
	queue.RegisterQueueServiceServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial fake server: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return fake, conn
}

// clusterPoolConfig renders a pool with the required attributes set, plus any extra lines.
// An extra line for a required attribute replaces the default one.
func clusterPoolConfig(name string, extraLines ...string) string {
	config := fmt.Sprintf("resource \"unionai_cluster_pool\" \"test\" {\n  name = %q\n", name)
	extra := strings.Join(extraLines, "\n")
	if !strings.Contains(extra, "object_store_uri") {
		config += "  object_store_uri = \"s3://bucket/prefix\"\n"
	}
	if !strings.Contains(extra, "secret_store_type") {
		config += "  secret_store_type = \"AWS_SECRETS_MANAGER\"\n"
	}
	return config + extra + "\n}\n"
}

func storedPoolConfig() *common.ClusterPoolConfig {
	return &common.ClusterPoolConfig{
		ObjectStoreRef: &common.ObjectStoreRef{Uri: "s3://bucket/prefix"},
		SecretStore:    &common.SecretStore{Type: common.SecretStore_SECRET_STORE_TYPE_AWS_SECRETS_MANAGER},
	}
}

func expectClusterPoolAction(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(clusterPoolTestAddress, action)},
	}
}

func TestClusterPoolResource_Lifecycle(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: fake.check("gpu", func(record *fakeClusterPoolRecord) error {
			if !record.deleted {
				return fmt.Errorf("pool was not deleted")
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{
				Config: clusterPoolConfig("gpu"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "id", "acme/gpu"),
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "org", "acme"),
					resource.TestCheckNoResourceAttr(clusterPoolTestAddress, "object_store_endpoint"),
					resource.TestCheckNoResourceAttr(clusterPoolTestAddress, "secret_store_locator"),
					resource.TestCheckNoResourceAttr(clusterPoolTestAddress, "image_registry"),
					fake.check("gpu", func(record *fakeClusterPoolRecord) error {
						if !proto.Equal(record.config, storedPoolConfig()) {
							return fmt.Errorf("unexpected config on server: %v", record.config)
						}
						return nil
					}),
				),
			},
			{
				Config: clusterPoolConfig("gpu",
					`object_store_uri = "s3://other"`,
					`object_store_endpoint = "https://minio.example.com"`,
					`secret_store_type = "GCP_SECRET_MANAGER"`,
					`secret_store_locator = "my-project"`,
					`image_registry = "registry.example.com/union"`,
				),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "secret_store_type", "GCP_SECRET_MANAGER"),
					fake.check("gpu", func(record *fakeClusterPoolRecord) error {
						want := &common.ClusterPoolConfig{
							ObjectStoreRef: &common.ObjectStoreRef{Uri: "s3://other", Endpoint: "https://minio.example.com"},
							SecretStore:    &common.SecretStore{Type: common.SecretStore_SECRET_STORE_TYPE_GCP_SECRET_MANAGER, Locator: "my-project"},
							ImageRegistry:  &common.ImageRegistry{Locator: "registry.example.com/union"},
						}
						if !proto.Equal(record.config, want) {
							return fmt.Errorf("unexpected config on server: %v", record.config)
						}
						return nil
					}),
				),
			},
			{ResourceName: clusterPoolTestAddress, ImportState: true, ImportStateId: "gpu", ImportStateVerify: true},
			{ResourceName: clusterPoolTestAddress, ImportState: true, ImportStateId: "acme/gpu", ImportStateVerify: true},
			{
				ResourceName:  clusterPoolTestAddress,
				ImportState:   true,
				ImportStateId: "acme/gpu/extra",
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			},
			// Optional attributes can be cleared again. The registry stays.
			{
				Config:           clusterPoolConfig("gpu"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(clusterPoolTestAddress, "object_store_endpoint"),
					resource.TestCheckNoResourceAttr(clusterPoolTestAddress, "secret_store_locator"),
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "image_registry", "registry.example.com/union"),
				),
			},
			{
				Config:           clusterPoolConfig("gpu-2"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionReplace),
			},
		},
	})
}

// Unlike a cluster, a pool may be called `default`.
func TestClusterPoolResource_DefaultPool(t *testing.T) {
	_, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: clusterPoolConfig("default"),
			Check:  resource.TestCheckResourceAttr(clusterPoolTestAddress, "id", "acme/default"),
		}},
	})
}

// A pool the control plane created on demand has no config. It imports, and the next apply
// fills the config in.
func TestClusterPoolResource_ImportPoolWithoutConfig(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	fake.pools["default"] = &fakeClusterPoolRecord{}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:             clusterPoolConfig("default"),
				ResourceName:       clusterPoolTestAddress,
				ImportState:        true,
				ImportStateId:      "default",
				ImportStatePersist: true,
			},
			{
				Config:           clusterPoolConfig("default"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionUpdate),
				Check: fake.check("default", func(record *fakeClusterPoolRecord) error {
					if !proto.Equal(record.config, storedPoolConfig()) {
						return fmt.Errorf("unexpected config on server: %v", record.config)
					}
					return nil
				}),
			},
		},
	})
}

// The control plane fills in a missing image registry from the first cluster that reports one.
// That must not show up as a change, and a later update must not wipe it.
func TestClusterPoolResource_AdoptsReportedImageRegistry(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	report := fake.edit("gpu", func(record *fakeClusterPoolRecord) {
		record.config.ImageRegistry = &common.ImageRegistry{Locator: "registry.example.com/reported"}
	})
	keepsRegistry := fake.check("gpu", func(record *fakeClusterPoolRecord) error {
		if got := record.config.GetImageRegistry().GetLocator(); got != "registry.example.com/reported" {
			return fmt.Errorf("image registry on server = %q", got)
		}
		return nil
	})

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				PreConfig:        report,
				Config:           clusterPoolConfig("gpu"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionNoop),
				Check:            resource.TestCheckResourceAttr(clusterPoolTestAddress, "image_registry", "registry.example.com/reported"),
			},
			{
				Config: clusterPoolConfig("gpu", `secret_store_locator = "123456789012:us-east-2"`),
				Check:  keepsRegistry,
			},
		},
	})
}

// planCheckFunc runs between plan and apply.
type planCheckFunc func()

func (f planCheckFunc) CheckPlan(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse) {
	f()
}

// A registry reported between plan and apply must not fail the apply as inconsistent.
func TestClusterPoolResource_ImageRegistryReportedBeforeApply(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				Config: clusterPoolConfig("gpu", `object_store_uri = "s3://other"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					planCheckFunc(fake.edit("gpu", func(record *fakeClusterPoolRecord) {
						record.config.ImageRegistry = &common.ImageRegistry{Locator: "registry.example.com/reported"}
					})),
				}},
				Check: resource.TestCheckResourceAttr(clusterPoolTestAddress, "image_registry", "registry.example.com/reported"),
			},
		},
	})
}

// One failed read-back after create is retried rather than reported.
func TestClusterPoolResource_ReadBackRetries(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	fake.getFailures = 1

	// With no pool to list beforehand, only the read-back can catch the mismatch.
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      clusterPoolConfig("gpu", `org = "other"`),
			ExpectError: regexp.MustCompile(`Cluster pool created in another organization`),
		}},
	})
}

// Update replaces the whole config on the server, so fields the provider does not know about have
// to be sent back.
func TestClusterPoolResource_UpdateKeepsUnknownFields(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	unknownField := protowire.AppendVarint(protowire.AppendTag(nil, 999, protowire.VarintType), 1)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				PreConfig: fake.edit("gpu", func(record *fakeClusterPoolRecord) {
					record.config.ObjectStoreRef.ProtoReflect().SetUnknown(unknownField)
				}),
				Config: clusterPoolConfig("gpu", `object_store_uri = "s3://other"`),
				Check: fake.check("gpu", func(record *fakeClusterPoolRecord) error {
					store := record.config.GetObjectStoreRef()
					if store.GetUri() != "s3://other" || string(store.ProtoReflect().GetUnknown()) != string(unknownField) {
						return fmt.Errorf("object store on server = %v", store)
					}
					return nil
				}),
			},
		},
	})
}

// An empty optional attribute means the same as omitting it, and does not produce a diff.
func TestClusterPoolResource_EmptyOptionalAttributes(t *testing.T) {
	_, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu", `object_store_endpoint = ""`, `secret_store_locator = ""`)},
		},
	})
}

// A pool that exists, live or soft-deleted, is reported with guidance and not adopted.
func TestClusterPoolResource_AlreadyExists(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	fake.pools["gpu"] = &fakeClusterPoolRecord{config: storedPoolConfig()}
	fake.pools["old"] = &fakeClusterPoolRecord{config: storedPoolConfig(), deleted: true}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      clusterPoolConfig("gpu"),
				ExpectError: regexp.MustCompile(`terraform import unionai_cluster_pool.example gpu`),
			},
			{
				Config:      clusterPoolConfig("old"),
				ExpectError: regexp.MustCompile(`flyte undelete cluster-pool old`),
			},
		},
	})
}

func TestClusterPoolResource_DeletedOutsideTerraform(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				PreConfig:          fake.edit("gpu", func(record *fakeClusterPoolRecord) { record.deleted = true }),
				Config:             clusterPoolConfig("gpu"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

// A pool with a live member stays in state when its destroy is refused. Once the member is being
// deleted, destroy waits for it and succeeds.
func TestClusterPoolResource_DestroyWithMembers(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: fake.check("gpu", func(record *fakeClusterPoolRecord) error {
			if !record.deleted {
				return fmt.Errorf("pool was not deleted")
			}
			return nil
		}),
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				PreConfig: fake.edit("gpu", func(record *fakeClusterPoolRecord) {
					record.clusters = map[string]cluster.ClusterState{"prod": cluster.ClusterState_CLUSTER_STATE_ACTIVE}
				}),
				Config:      clusterPoolConfig("gpu"),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`cluster "prod" \(active\)`),
			},
			{
				PreConfig: fake.edit("gpu", func(record *fakeClusterPoolRecord) {
					record.clusters["prod"] = cluster.ClusterState_CLUSTER_STATE_DELETING
					firstWait := fake.attempts
					fake.onDelete = func(attempt int) {
						if attempt > firstWait+3 {
							record.clusters = nil
						}
					}
				}),
				Config:           clusterPoolConfig("gpu"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionNoop),
			},
		},
	})
}

// A failed read-back after create keeps the pool in state, so the next apply does not create it
// again.
func TestClusterPoolResource_ReadBackFailsAfterCreate(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	fake.getFailures = readBackAttempts

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: clusterPoolConfig("gpu"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "id", "acme/gpu"),
					resource.TestCheckResourceAttr(clusterPoolTestAddress, "object_store_uri", "s3://bucket/prefix"),
				),
			},
			{
				Config:           clusterPoolConfig("gpu"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionNoop),
			},
		},
	})
	if fake.creates != 1 {
		t.Errorf("Create was called %d times, want 1", fake.creates)
	}
}

// The control plane ignores the organization in the request. A pool must not be created, changed
// or deleted in the caller's organization when the configuration names another one.
func TestClusterPoolResource_OrgMismatch(t *testing.T) {
	otherOrg := clusterPoolConfig("gpu", `org = "other"`)

	t.Run("refused before create", func(t *testing.T) {
		fake, factories := newClusterPoolTestServer(t)
		fake.pools["existing"] = &fakeClusterPoolRecord{config: storedPoolConfig()}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: otherOrg, ExpectError: regexp.MustCompile(`Organization mismatch`)}},
		})
		if fake.creates != 0 {
			t.Errorf("Create was called %d times, want 0", fake.creates)
		}
	})

	// Without any pool to list, the mismatch only shows once the pool exists.
	t.Run("reported after create", func(t *testing.T) {
		_, factories := newClusterPoolTestServer(t)
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: otherOrg, ExpectError: regexp.MustCompile(`Cluster pool created in another organization`)}},
		})
	})

	t.Run("refused on import", func(t *testing.T) {
		fake, factories := newClusterPoolTestServer(t)
		fake.pools["gpu"] = &fakeClusterPoolRecord{config: storedPoolConfig()}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps: []resource.TestStep{{
				Config: otherOrg, ResourceName: clusterPoolTestAddress, ImportState: true,
				ImportStateId: "other/gpu", ExpectError: regexp.MustCompile(`Organization mismatch`),
			}},
		})
	})

	// The API key moves to another organization that has a pool of the same name.
	t.Run("refused on destroy", func(t *testing.T) {
		fake, factories := newClusterPoolTestServer(t)
		moveCaller := func(org string) func() {
			return func() {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				fake.callerOrg = org
			}
		}
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps: []resource.TestStep{
				{Config: clusterPoolConfig("gpu")},
				{
					PreConfig: moveCaller("other"), Config: clusterPoolConfig("gpu"), Destroy: true,
					ExpectError: regexp.MustCompile(`Organization mismatch`),
				},
				{PreConfig: moveCaller("acme"), Config: clusterPoolConfig("gpu")},
			},
		})
	})
}

// The API key moves to an organization that has pools, but none of this name. The pool still exists
// where it was, so it must not be dropped from state.
func TestClusterPoolResource_NotFoundInAnotherOrg(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)
	moveCaller := func(org string, deleted bool) func() {
		return func() {
			fake.mu.Lock()
			defer fake.mu.Unlock()
			fake.callerOrg = org
			fake.pools["gpu"].deleted = deleted
			fake.pools["unrelated"] = &fakeClusterPoolRecord{config: storedPoolConfig()}
		}
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu")},
			{
				PreConfig: moveCaller("other", true), Config: clusterPoolConfig("gpu"),
				ExpectError: regexp.MustCompile(`Organization mismatch`),
			},
			{
				PreConfig: moveCaller("acme", false), Config: clusterPoolConfig("gpu"),
				ConfigPlanChecks: expectClusterPoolAction(plancheck.ResourceActionNoop),
			},
		},
	})
}

func TestClusterPoolResource_RespectsAllowedOrgs(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t, "acme")
	notAllowed := regexp.MustCompile(`Union.ai org other is not allowed`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: clusterPoolConfig("gpu", `org = "other"`), ExpectError: notAllowed},
			{
				Config:        clusterPoolConfig("gpu", `org = "other"`),
				ResourceName:  clusterPoolTestAddress,
				ImportState:   true,
				ImportStateId: "other/gpu",
				ExpectError:   notAllowed,
			},
		},
	})
	if fake.creates != 0 {
		t.Errorf("Create was called %d times, want 0", fake.creates)
	}
}

func TestClusterPoolResource_InvalidConfig(t *testing.T) {
	_, factories := newClusterPoolTestServer(t)

	for _, testCase := range []struct {
		name   string
		config string
		want   string
	}{
		{"empty name", clusterPoolConfig(""), `Invalid cluster pool name`},
		{"slash in name", clusterPoolConfig("acme/gpu"), `Invalid cluster pool name`},
		{"empty org", clusterPoolConfig("gpu", `org = ""`), `Invalid Attribute Value Length`},
		{"bucket without scheme", clusterPoolConfig("gpu", `object_store_uri = "my-bucket"`), `must be a URI with a scheme`},
		{"unknown secret store", clusterPoolConfig("gpu", `secret_store_type = "aws"`), `AWS_SECRETS_MANAGER`},
		{"empty image registry", clusterPoolConfig("gpu", `image_registry = ""`), `Invalid Attribute Value Length`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{
					{Config: testCase.config, PlanOnly: true, ExpectError: regexp.MustCompile(testCase.want)},
				},
			})
		})
	}
}

// A value unknown during planning is validated once it is known, before anything is created.
func TestClusterPoolResource_ValueResolvesToEmpty(t *testing.T) {
	fake, factories := newClusterPoolTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: `
resource "terraform_data" "empty" {
  input = ""
}
` + clusterPoolConfig("gpu", `image_registry = terraform_data.empty.output`),
			ExpectError: regexp.MustCompile(`image_registry string length must be at least 1`),
		}},
	})
	if fake.creates != 0 {
		t.Errorf("Create was called %d times, want 0", fake.creates)
	}
}
