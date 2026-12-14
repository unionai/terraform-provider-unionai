package provider

import (
	"context"
	"fmt"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/flyteorg/flyte/flyteidl/gen/pb-go/flyteidl/core"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/unionai/cloud/gen/pb-go/cluster"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// fakeManagedClusterServer implements GetNodeGroups and SetNodeGroups the way the control plane
// does: writes replace the whole set, the generation moves only when the content changes, and a
// stale expected_generation is refused with Aborted.
type fakeManagedClusterServer struct {
	cluster.UnimplementedManagedClusterServiceServer

	mu       sync.Mutex
	clusters map[string]*fakeCluster
	// beforeSet, when set, runs once inside the next SetNodeGroups, to simulate an edit that
	// lands between Terraform's read and its write.
	beforeSet func(managed *fakeCluster)
}

type fakeCluster struct {
	groups     []*cluster.NodeGroup
	generation uint64
	byoc       bool
}

func (s *fakeManagedClusterServer) lookup(org, name string) (*fakeCluster, error) {
	managed, ok := s.clusters[org+"/"+name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "cluster %s/%s not found", org, name)
	}
	return managed, nil
}

func (s *fakeManagedClusterServer) GetNodeGroups(ctx context.Context, req *cluster.GetNodeGroupsRequest) (*cluster.GetNodeGroupsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	managed, err := s.lookup(req.GetId().GetOrg().GetName(), req.GetId().GetName())
	if err != nil {
		return nil, err
	}
	groups := cloneNodeGroups(managed.groups)
	for _, group := range groups {
		for _, accelerator := range group.GetAccelerators() {
			if accelerator.PartitionStrategy == nil {
				accelerator.PartitionStrategy = cluster.PartitionStrategy_PARTITION_STRATEGY_UNKNOWN.Enum()
			}
		}
	}
	return &cluster.GetNodeGroupsResponse{NodeGroups: groups, Generation: managed.generation}, nil
}

func (s *fakeManagedClusterServer) SetNodeGroups(ctx context.Context, req *cluster.SetNodeGroupsRequest) (*cluster.SetNodeGroupsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	managed, err := s.lookup(req.GetId().GetOrg().GetName(), req.GetId().GetName())
	if err != nil {
		return nil, err
	}
	if managed.byoc {
		return nil, status.Error(codes.PermissionDenied, "node groups of a Union-provisioned cluster are managed by Union")
	}
	if s.beforeSet != nil {
		s.beforeSet(managed)
		s.beforeSet = nil
	}
	if req.GetExpectedGeneration() != 0 && req.GetExpectedGeneration() != managed.generation {
		return nil, status.Errorf(codes.Aborted, "expected generation %d, cluster is at %d", req.GetExpectedGeneration(), managed.generation)
	}
	if !equalNodeGroups(managed.groups, req.GetNodeGroups()) {
		managed.generation++
	}
	managed.groups = cloneNodeGroups(req.GetNodeGroups())
	return &cluster.SetNodeGroupsResponse{Generation: managed.generation}, nil
}

func (s *fakeManagedClusterServer) groups(key string) []*cluster.NodeGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneNodeGroups(s.clusters[key].groups)
}

func cloneNodeGroups(groups []*cluster.NodeGroup) []*cluster.NodeGroup {
	cloned := make([]*cluster.NodeGroup, 0, len(groups))
	for _, group := range groups {
		cloned = append(cloned, proto.Clone(group).(*cluster.NodeGroup))
	}
	return cloned
}

func equalNodeGroups(left, right []*cluster.NodeGroup) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !proto.Equal(left[i], right[i]) {
			return false
		}
	}
	return true
}

// nodeGroupsTestProvider is the real provider with Configure swapped out, so it talks to an
// in-process fake instead of a control plane.
type nodeGroupsTestProvider struct {
	UnionaiProvider
	conn        *grpc.ClientConn
	allowedOrgs []string
}

func (p *nodeGroupsTestProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	client := &providerContext{conn: p.conn, org: "acme", allowedOrgs: p.allowedOrgs}
	resp.ResourceData = client
	resp.DataSourceData = client
}

func (p *nodeGroupsTestProvider) Resources(ctx context.Context) []func() frameworkresource.Resource {
	return []func() frameworkresource.Resource{NewNodeGroupsResource}
}

func (p *nodeGroupsTestProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{NewNodeGroupsDataSource}
}

// newNodeGroupsTestServer starts the fake with a customer-managed cluster `acme/prod` and a
// BYOC cluster `acme/byoc`, and returns provider factories wired to it. allowedOrgs stands in for
// the provider's allowed_orgs.
func newNodeGroupsTestServer(t *testing.T, allowedOrgs ...string) (*fakeManagedClusterServer, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()
	requireTerraform(t)

	fake := &fakeManagedClusterServer{clusters: map[string]*fakeCluster{
		"acme/prod":  {},
		"acme/byoc":  {byoc: true},
		"other/prod": {},
	}}

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	cluster.RegisterManagedClusterServiceServer(server, fake)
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

	factories := map[string]func() (tfprotov6.ProviderServer, error){
		"unionai": providerserver.NewProtocol6WithError(&nodeGroupsTestProvider{UnionaiProvider: UnionaiProvider{version: "test"}, conn: conn, allowedOrgs: allowedOrgs}),
	}
	return fake, factories
}

const nodeGroupCPU = `
  node_group {
    name                  = "cpu-general"
    min_nodes             = 0
    spot_instances        = false
    node_disk_size_gbs    = 100
    max_nodes             = 10
    node_instance_types   = ["m6i.2xlarge"]
    capacity_types        = ["ON_DEMAND"]
    labels                = { workload = "general" }
    allocatable_resources = { cpu = "8", memory = "32Gi" }
  }
`

func nodeGroupGPU(maxNodes int, acceleratorAttributes ...string) string {
	var extraAttributes string
	if len(acceleratorAttributes) > 0 {
		extraAttributes = "\n      " + strings.Join(acceleratorAttributes, "\n      ")
	}
	return fmt.Sprintf(`
  node_group {
    name                = "gpu-a100"
    max_nodes           = %d
    node_disk_size_gbs  = 500
    node_instance_types = ["p4d.24xlarge"]
    capacity_types      = ["SPOT", "ON_DEMAND"]
    architecture        = "AMD64"
    weight              = 50
    max_pods            = 110
    limits              = { "nvidia.com/gpu" = "32" }

    taint {
      key    = "nvidia.com/gpu"
      value  = "present"
      effect = "NoSchedule"
    }

    taint {
      key    = "dedicated"
      effect = "NoExecute"
    }

    accelerator {
      device       = "A100"
      manufacturer = "NVIDIA"
      count        = 8%s
    }
  }
`, maxNodes, extraAttributes)
}

func nodeGroupsConfig(clusterName string, groups ...string) string {
	config := fmt.Sprintf("resource \"unionai_node_groups\" \"test\" {\n  cluster = %q\n", clusterName)
	for _, group := range groups {
		config += group
	}
	return config + "}\n"
}

func TestNodeGroupsResource_Lifecycle(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if groups := fake.groups("acme/prod"); len(groups) != 0 {
				return fmt.Errorf("expected destroy to leave no node groups, found %d", len(groups))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: nodeGroupsConfig("prod", nodeGroupCPU, nodeGroupGPU(4)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_node_groups.test", "id", "acme/prod"),
					resource.TestCheckResourceAttr("unionai_node_groups.test", "org", "acme"),
					resource.TestCheckResourceAttr("unionai_node_groups.test", "generation", "1"),
					resource.TestCheckResourceAttr("unionai_node_groups.test", "node_group.#", "2"),
					resource.TestCheckTypeSetElemNestedAttrs("unionai_node_groups.test", "node_group.*", map[string]string{
						"name":           "cpu-general",
						"min_nodes":      "0",
						"spot_instances": "false",
						"taint.#":        "0",
					}),
					resource.TestCheckTypeSetElemNestedAttrs("unionai_node_groups.test", "node_group.*", map[string]string{
						"name":    "gpu-a100",
						"taint.#": "2",
					}),
					func(*terraform.State) error {
						groups := fake.groups("acme/prod")
						if len(groups) != 2 || groups[0].GetName() != "cpu-general" || groups[1].GetName() != "gpu-a100" {
							return fmt.Errorf("unexpected groups on server: %v", groups)
						}
						gpu := groups[1]
						if gpu.GetTaints()[0].GetEffect() != cluster.TaintEffect_NO_SCHEDULE ||
							gpu.GetWeight() != 50 ||
							gpu.GetArchitecture() != cluster.NodeArchitecture_NODE_ARCHITECTURE_AMD64 ||
							gpu.GetCapacityTypes()[0] != cluster.CapacityType_CAPACITY_TYPE_SPOT ||
							gpu.GetAccelerators()[0].GetCount() != 8 {
							return fmt.Errorf("gpu group stored wrongly: %v", gpu)
						}
						if groups[0].Weight != nil {
							return fmt.Errorf("unset weight was sent as %d", groups[0].GetWeight())
						}
						return nil
					},
				),
			},
			// Reordering the blocks is not a change.
			{
				Config:   nodeGroupsConfig("prod", nodeGroupGPU(4), nodeGroupCPU),
				PlanOnly: true,
			},
			// Dropping a group deletes it; changing one moves the generation.
			{
				Config: nodeGroupsConfig("prod", nodeGroupGPU(8)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_node_groups.test", "generation", "2"),
					resource.TestCheckResourceAttr("unionai_node_groups.test", "node_group.#", "1"),
					func(*terraform.State) error {
						groups := fake.groups("acme/prod")
						if len(groups) != 1 || groups[0].GetMaxNodes() != 8 {
							return fmt.Errorf("unexpected groups on server: %v", groups)
						}
						return nil
					},
				),
			},
			// An edit that lands between refresh and apply makes the write fail rather than clobber it.
			{
				PreConfig: func() {
					fake.mu.Lock()
					fake.beforeSet = func(managed *fakeCluster) { managed.generation++ }
					fake.mu.Unlock()
				},
				Config:      nodeGroupsConfig("prod", nodeGroupGPU(6)),
				ExpectError: regexp.MustCompile(`Node groups changed outside Terraform`),
			},
			// The next run refreshes the generation and goes through.
			{
				Config: nodeGroupsConfig("prod", nodeGroupGPU(6)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_node_groups.test", "generation", "4"),
				),
			},
			{
				ResourceName:      "unionai_node_groups.test",
				ImportState:       true,
				ImportStateId:     "acme/prod",
				ImportStateVerify: true,
			},
			{
				ResourceName:      "unionai_node_groups.test",
				ImportState:       true,
				ImportStateId:     "prod",
				ImportStateVerify: true,
			},
			{
				Config: nodeGroupsConfig("prod", nodeGroupGPU(6)) + `
data "unionai_node_groups" "test" {
  cluster = "prod"
  depends_on = [unionai_node_groups.test]
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "id", "acme/prod"),
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "generation", "4"),
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "node_group.0.name", "gpu-a100"),
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "node_group.0.taint.0.effect", "NoSchedule"),
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "node_group.0.accelerator.0.device", "A100"),
					resource.TestCheckResourceAttr("data.unionai_node_groups.test", "node_group.0.limits.nvidia.com/gpu", "32"),
				),
			},
		},
	})
}

func TestNodeGroupsResource_PreservesServerMetadata(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t)
	layout := &cluster.StaticPartitionLayout{
		SlicesPerDevice: []*cluster.PartitionSlice{{Profile: "1g.5gb", Count: 7}},
	}
	shape := &cluster.NodeGroupShape{
		InstanceType: "p4d.24xlarge",
		AllocatableResources: []*core.Resources_ResourceEntry{
			{Name: core.Resources_CPU, Value: "96"},
			{Name: core.Resources_MEMORY, Value: "1Ti"},
		},
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: nodeGroupsConfig("prod", nodeGroupGPU(4))},
			{
				PreConfig: func() {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					managed := fake.clusters["acme/prod"]
					group := managed.groups[0]
					group.Accelerators[0].Layout = &cluster.NodeGroupAccelerator_StaticLayout{StaticLayout: layout}
					group.Shapes = []*cluster.NodeGroupShape{shape}
					managed.generation++
				},
				Config: nodeGroupsConfig("prod", nodeGroupGPU(8)),
				Check: func(*terraform.State) error {
					group := fake.groups("acme/prod")[0]
					if group.GetMaxNodes() != 8 {
						return fmt.Errorf("max_nodes = %d, want 8", group.GetMaxNodes())
					}
					if got := group.GetAccelerators()[0].GetStaticLayout(); !proto.Equal(got, layout) {
						return fmt.Errorf("static layout = %v, want %v", got, layout)
					}
					if shapes := group.GetShapes(); len(shapes) != 1 || !proto.Equal(shapes[0], shape) {
						return fmt.Errorf("shapes = %v, want %v", shapes, shape)
					}
					return nil
				},
			},
			{
				Config: nodeGroupsConfig("prod", nodeGroupGPU(8, `partition_strategy = "PARTITION_STRATEGY_NONE"`)),
				Check: func(*terraform.State) error {
					group := fake.groups("acme/prod")[0]
					if group.GetAccelerators()[0].GetLayout() != nil || len(group.GetShapes()) != 0 {
						return fmt.Errorf("layout or shapes carried over after strategy changed: %v", group)
					}
					return nil
				},
			},
		},
	})
}

// Drift made outside Terraform shows up in the plan.
func TestNodeGroupsResource_DetectsDrift(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: nodeGroupsConfig("prod", nodeGroupCPU),
			},
			{
				PreConfig: func() {
					fake.mu.Lock()
					defer fake.mu.Unlock()
					managed := fake.clusters["acme/prod"]
					managed.groups[0].MaxNodes = 99
					managed.generation++
				},
				Config:             nodeGroupsConfig("prod", nodeGroupCPU),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			// Applying puts the configuration back. It also refreshes the stored generation, which
			// the post-test destroy (run without a refresh) needs.
			{
				Config: nodeGroupsConfig("prod", nodeGroupCPU),
				Check: func(*terraform.State) error {
					if groups := fake.groups("acme/prod"); groups[0].GetMaxNodes() != 10 {
						return fmt.Errorf("max_nodes = %d, want 10", groups[0].GetMaxNodes())
					}
					return nil
				},
			},
		},
	})
}

func TestNodeGroupsResource_BYOCClusterRefused(t *testing.T) {
	_, factories := newNodeGroupsTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      nodeGroupsConfig("byoc", nodeGroupCPU),
				ExpectError: regexp.MustCompile(`Not permitted to manage node groups`),
			},
		},
	})
}

func TestNodeGroupsResource_RespectsAllowedOrgs(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t, "acme")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "unionai_node_groups" "test" {
  org     = "other"
  cluster = "prod"
` + nodeGroupCPU + `
}
`,
				ExpectError: regexp.MustCompile(`Union.ai org other is not allowed`),
			},
			{
				Config: `
data "unionai_node_groups" "test" {
  org     = "other"
  cluster = "prod"
}
`,
				ExpectError: regexp.MustCompile(`Union.ai org other is not allowed`),
			},
			{
				Config:        `resource "unionai_node_groups" "test" {}`,
				ResourceName:  "unionai_node_groups.test",
				ImportState:   true,
				ImportStateId: "other/prod",
				ExpectError:   regexp.MustCompile(`Union.ai org other is not allowed`),
			},
		},
	})

	if groups := fake.clusters["other/prod"].groups; len(groups) != 0 {
		t.Errorf("other/prod was written despite allowed_orgs: %v", groups)
	}
}

// A value unknown at plan time skips ValidateConfig, so it must be checked at apply rather than
// wrapped into a uint32 (4294967296 would become 0, meaning unbounded).
func TestNodeGroupsResource_ValidatesAtApply(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "terraform_data" "max_nodes" {
  input = 4294967296
}

resource "unionai_node_groups" "test" {
  cluster = "prod"

  node_group {
    name                = "cpu"
    max_nodes           = terraform_data.max_nodes.output
    node_disk_size_gbs  = 100
    node_instance_types = ["m6i.2xlarge"]
  }
}
`,
				ExpectError: regexp.MustCompile(`max_nodes must be between 0 and 4294967295`),
			},
		},
	})

	if generation := fake.clusters["acme/prod"].generation; generation != 0 {
		t.Errorf("acme/prod was written despite an invalid max_nodes (generation %d)", generation)
	}
}

// A group whose taints are unknown at plan time is skipped, but the other groups are still
// checked.
func TestNodeGroupsResource_ValidatesKnownGroupsAtPlan(t *testing.T) {
	_, factories := newNodeGroupsTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "terraform_data" "taints" {
  input = [{ key = "k", effect = "NoSchedule" }]
}

resource "unionai_node_groups" "test" {
  cluster = "prod"

  node_group {
    name                = "1-bad"
    node_disk_size_gbs  = 100
    node_instance_types = ["m6i.2xlarge"]
  }

  node_group {
    name                = "dynamic"
    node_disk_size_gbs  = 100
    node_instance_types = ["m6i.2xlarge"]

    dynamic "taint" {
      for_each = terraform_data.taints.output
      content {
        key    = taint.value.key
        effect = taint.value.effect
      }
    }
  }
}
`,
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`Invalid node group name`),
			},
		},
	})
}

func TestNodeGroupsResource_PartitionStrategy(t *testing.T) {
	fake, factories := newNodeGroupsTestServer(t)
	var steps []resource.TestStep
	for _, testCase := range []struct {
		name  string
		value *cluster.PartitionStrategy
	}{
		{"PARTITION_STRATEGY_NONE", cluster.PartitionStrategy_PARTITION_STRATEGY_NONE.Enum()},
		{"PARTITION_STRATEGY_SINGLE", cluster.PartitionStrategy_PARTITION_STRATEGY_SINGLE.Enum()},
		{"PARTITION_STRATEGY_MIXED", cluster.PartitionStrategy_PARTITION_STRATEGY_MIXED.Enum()},
		{"unset", nil},
	} {
		group := nodeGroupGPU(4)
		check := resource.TestCheckNoResourceAttr("data.unionai_node_groups.test", "node_group.0.accelerator.0.partition_strategy")
		if testCase.value != nil {
			group = nodeGroupGPU(4, fmt.Sprintf("partition_strategy = %q", testCase.name))
			check = resource.TestCheckResourceAttr("data.unionai_node_groups.test", "node_group.0.accelerator.0.partition_strategy", testCase.name)
		}
		steps = append(steps, resource.TestStep{
			Config: nodeGroupsConfig("prod", group) + `
data "unionai_node_groups" "test" {
  cluster = "prod"
  depends_on = [unionai_node_groups.test]
}
`,
			Check: resource.ComposeTestCheckFunc(check, func(_ *terraform.State) error {
				actual := fake.groups("acme/prod")[0].GetAccelerators()[0]
				want := &cluster.NodeGroupAccelerator{PartitionStrategy: testCase.value}
				if (actual.PartitionStrategy == nil) != (want.PartitionStrategy == nil) ||
					actual.GetPartitionStrategy() != want.GetPartitionStrategy() {
					return fmt.Errorf("accelerator partition strategy (%s) sent to API: got %v, want %v", testCase.name, actual, want)
				}
				return nil
			}),
		})
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: factories, Steps: steps})
}

func TestNodeGroupsResource_ValidatesAtPlan(t *testing.T) {
	_, factories := newNodeGroupsTestServer(t)

	group := func(body string) string {
		return fmt.Sprintf(`
  node_group {
    node_disk_size_gbs  = 100
    node_instance_types = ["m6i.2xlarge"]
    %s
  }
`, body)
	}

	cases := map[string]struct {
		groups []string
		err    string
	}{
		"bad name":                   {[]string{group(`name = "1-bad"`)}, `Invalid node group name`},
		"duplicate name":             {[]string{group(`name = "a"`), group(`name = "a"` + "\n    max_nodes = 3")}, `Duplicate node group name`},
		"weight":                     {[]string{group("name = \"a\"\n    weight = 0")}, `weight must be between 1 and 100`},
		"capacity type":              {[]string{group("name = \"a\"\n    capacity_types = [\"PREEMPTIBLE\"]")}, `capacity_types entries must be one of`},
		"architecture":               {[]string{group("name = \"a\"\n    architecture = \"x86\"")}, `architecture must be one of`},
		"bounds":                     {[]string{group("name = \"a\"\n    min_nodes = 5\n    max_nodes = 2")}, `min_nodes \(5\) is greater than max_nodes`},
		"disk size":                  {[]string{"\n  node_group {\n    name = \"a\"\n    node_disk_size_gbs = 0\n    node_instance_types = [\"m\"]\n  }\n"}, `node_disk_size_gbs must be between 1`},
		"no instance types":          {[]string{"\n  node_group {\n    name = \"a\"\n    node_disk_size_gbs = 1\n    node_instance_types = []\n  }\n"}, `at least one instance type`},
		"taint effect":               {[]string{group("name = \"a\"\n    taint {\n      key = \"k\"\n      effect = \"NO_SCHEDULE\"\n    }")}, `taint effect must be one of`},
		"resource name":              {[]string{group("name = \"a\"\n    allocatable_resources = { CPU = \"1\" }")}, `allocatable_resources keys must be one of`},
		"short partition strategy":   {[]string{nodeGroupGPU(4, `partition_strategy = "mixed"`)}, `partition_strategy must be one of\s+PARTITION_STRATEGY_MIXED,\s+PARTITION_STRATEGY_NONE,\s+PARTITION_STRATEGY_SINGLE`},
		"unknown partition strategy": {[]string{nodeGroupGPU(4, `partition_strategy = "PARTITION_STRATEGY_UNKNOWN"`)}, `partition_strategy must be one of`},
		"accelerator count":          {[]string{group("name = \"a\"\n    accelerator {\n      device = \"T4\"\n      manufacturer = \"NVIDIA\"\n      count = 0\n    }")}, `accelerator count must be greater than 0`},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{
					{
						Config:      nodeGroupsConfig("prod", tc.groups...),
						PlanOnly:    true,
						ExpectError: regexp.MustCompile(tc.err),
					},
				},
			})
		})
	}
}

// A value the provider has no name for is reported rather than stored as something the
// provider would then refuse to write back.
func TestNodeGroupToModelRejectsUnknownEnums(t *testing.T) {
	_, diags := nodeGroupToModel(context.Background(), &cluster.NodeGroup{
		Name:          "a",
		Taints:        []*cluster.Taint{{Key: "k", Effect: cluster.TaintEffect(99)}},
		Architecture:  cluster.NodeArchitecture(99),
		CapacityTypes: []cluster.CapacityType{cluster.CapacityType(99)},
		Accelerators:  []*cluster.NodeGroupAccelerator{{PartitionStrategy: cluster.PartitionStrategy(99).Enum()}},
	})
	if got := len(diags.Errors()); got != 4 {
		t.Fatalf("got %d errors, want 4: %v", got, diags)
	}
	for _, wanted := range []string{"taint effect", "architecture", "capacity type", "accelerator partition strategy"} {
		found := false
		for _, err := range diags.Errors() {
			if regexp.MustCompile(wanted).MatchString(err.Summary()) {
				found = true
			}
		}
		if !found {
			t.Errorf("no error about %s in %v", wanted, diags)
		}
	}
}

func TestNodeGroupConversionRoundTrip(t *testing.T) {
	weight := int32(20)
	original := &cluster.NodeGroup{
		Name:              "gpu-a100",
		MinNodes:          1,
		MaxNodes:          4,
		NodeDiskSizeGbs:   500,
		NodeInstanceTypes: []string{"p4d.24xlarge", "p5.48xlarge"},
		SpotInstances:     true,
		AllocatableResources: []*core.Resources_ResourceEntry{
			{Name: core.Resources_CPU, Value: "96"},
			{Name: core.Resources_EPHEMERAL_STORAGE, Value: "1Ti"},
			{Name: core.Resources_GPU, Value: "8"},
		},
		Labels: map[string]string{"workload": "gpu"},
		Taints: []*cluster.Taint{
			{Key: "nvidia.com/gpu", Value: "present", Effect: cluster.TaintEffect_NO_SCHEDULE},
			{Key: "dedicated", Effect: cluster.TaintEffect_PREFER_NO_SCHEDULE},
		},
		Accelerators: []*cluster.NodeGroupAccelerator{
			{
				Device:            "A100",
				Manufacturer:      "NVIDIA",
				Count:             8,
				PartitionSize:     "1g.5gb",
				PartitionStrategy: cluster.PartitionStrategy_PARTITION_STRATEGY_SINGLE.Enum(),
			},
		},
		Architecture:  cluster.NodeArchitecture_NODE_ARCHITECTURE_ARM64,
		CapacityTypes: []cluster.CapacityType{cluster.CapacityType_CAPACITY_TYPE_SPOT, cluster.CapacityType_CAPACITY_TYPE_RESERVED},
		Weight:        &weight,
		MaxPods:       110,
		Limits:        map[string]string{"cpu": "1000", "nvidia.com/gpu": "32"},
	}

	ctx := context.Background()
	model, diags := nodeGroupToModel(ctx, original)
	if diags.HasError() {
		t.Fatalf("to model: %v", diags)
	}
	if got := validateNodeGroup(ctx, model); got.HasError() {
		t.Fatalf("a stored group failed validation: %v", got)
	}
	roundTripped, diags := nodeGroupFromModel(ctx, model)
	if diags.HasError() {
		t.Fatalf("from model: %v", diags)
	}
	if !proto.Equal(original, roundTripped) {
		t.Errorf("round trip changed the group:\n got: %v\nwant: %v", roundTripped, original)
	}
}

// A group read with no prior (an import) has zero values as null, so a configuration that omits
// them plans no change; one whose prior set them explicitly keeps them.
func TestFitNodeGroupToPrior(t *testing.T) {
	ctx := context.Background()
	model, diags := nodeGroupToModel(ctx, &cluster.NodeGroup{
		Name:   "a",
		Taints: []*cluster.Taint{{Key: "k", Effect: cluster.TaintEffect_NO_SCHEDULE}},
	})
	if diags.HasError() {
		t.Fatalf("to model: %v", diags)
	}
	if model.Taints == nil || model.Accelerators == nil {
		t.Error("taints and accelerators must be empty, not nil")
	}

	fitted := fitNodeGroupToPrior(model, nodeGroupModel{})
	for name, value := range map[string]attr.Value{
		"min_nodes": fitted.MinNodes, "max_nodes": fitted.MaxNodes, "max_pods": fitted.MaxPods,
		"spot_instances": fitted.SpotInstances, "capacity_types": fitted.CapacityTypes, "labels": fitted.Labels,
		"limits": fitted.Limits, "allocatable_resources": fitted.AllocatableResources,
		"weight": fitted.Weight, "architecture": fitted.Architecture, "taint.value": fitted.Taints[0].Value,
	} {
		if !value.IsNull() {
			t.Errorf("%s = %v, want null", name, value)
		}
	}

	emptyMap, _ := types.MapValue(types.StringType, nil)
	prior := nodeGroupModel{
		MinNodes:      types.Int64Value(0),
		SpotInstances: types.BoolValue(false),
		Labels:        emptyMap,
		Taints:        []taintModel{{Value: types.StringValue("")}},
	}
	fitted = fitNodeGroupToPrior(model, prior)
	if fitted.MinNodes.IsNull() || fitted.SpotInstances.IsNull() || fitted.Labels.IsNull() || fitted.Taints[0].Value.IsNull() {
		t.Errorf("explicit zero values in prior were not kept: %+v", fitted)
	}
	if !fitted.MaxNodes.IsNull() {
		t.Errorf("max_nodes = %v, want null", fitted.MaxNodes)
	}
}

// TestAccNodeGroupsResource runs against a live control plane. It replaces every node group on
// the cluster named by UNIONAI_TEST_NODE_GROUPS_CLUSTER, which must be customer-managed, and
// leaves it with none, so point it at a cluster set aside for testing.
func TestAccNodeGroupsResource(t *testing.T) {
	clusterName := os.Getenv("UNIONAI_TEST_NODE_GROUPS_CLUSTER")
	if clusterName == "" {
		t.Skip("UNIONAI_TEST_NODE_GROUPS_CLUSTER must be set to a customer-managed test cluster")
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: nodeGroupsConfig(clusterName, nodeGroupCPU, nodeGroupGPU(4)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_node_groups.test", "node_group.#", "2"),
					resource.TestCheckResourceAttrSet("unionai_node_groups.test", "generation"),
				),
			},
			{
				Config:   nodeGroupsConfig(clusterName, nodeGroupGPU(4), nodeGroupCPU),
				PlanOnly: true,
			},
			{
				Config: nodeGroupsConfig(clusterName, nodeGroupGPU(8)),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_node_groups.test", "node_group.#", "1"),
				),
			},
			{
				ResourceName:      "unionai_node_groups.test",
				ImportState:       true,
				ImportStateId:     clusterName,
				ImportStateVerify: true,
			},
		},
	})
}
