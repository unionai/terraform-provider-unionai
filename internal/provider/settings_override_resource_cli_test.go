package provider

import (
	"context"
	"net"
	"regexp"
	"sync"
	"testing"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	frameworkresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// These tests run the real Terraform CLI against the in-memory settings service, to cover what
// only Terraform's planning decides: whether a change is an update or a replacement, and which
// configurations are refused before anything is written.

// fakeSettingsServer serves fakeSettingsService over gRPC.
type fakeSettingsServer struct {
	settings.UnimplementedSettingsServiceServer

	mu   sync.Mutex
	fake *fakeSettingsService
}

func (s *fakeSettingsServer) GetSettingsForEdit(ctx context.Context, in *settings.GetSettingsForEditRequest) (*settings.GetSettingsForEditResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fake.GetSettingsForEdit(ctx, in)
}

func (s *fakeSettingsServer) CreateSettings(ctx context.Context, in *settings.CreateSettingsRequest) (*settings.CreateSettingsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fake.CreateSettings(ctx, in)
}

func (s *fakeSettingsServer) UpdateSettings(ctx context.Context, in *settings.UpdateSettingsRequest) (*settings.UpdateSettingsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fake.UpdateSettings(ctx, in)
}

// writes returns how many CreateSettings and UpdateSettings calls the fake has served.
func (s *fakeSettingsServer) writes() (creates, updates int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fake.creates, s.fake.updates
}

// settingsOverrideTestProvider is the real provider with Configure swapped out, so it talks to
// the in-process fake instead of a control plane.
type settingsOverrideTestProvider struct {
	UnionaiProvider
	conn *grpc.ClientConn
}

func (p *settingsOverrideTestProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	client := &providerContext{conn: p.conn, org: "acme"}
	resp.ResourceData = client
	resp.DataSourceData = client
}

func (p *settingsOverrideTestProvider) Resources(ctx context.Context) []func() frameworkresource.Resource {
	return []func() frameworkresource.Resource{NewSettingsOverrideResource}
}

func (p *settingsOverrideTestProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return nil
}

func newSettingsOverrideTestServer(t *testing.T) (*fakeSettingsServer, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()
	requireTerraform(t)

	fake := &fakeSettingsServer{fake: newFakeSettingsService("acme")}

	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	settings.RegisterSettingsServiceServer(server, fake)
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
		"unionai": providerserver.NewProtocol6WithError(&settingsOverrideTestProvider{UnionaiProvider: UnionaiProvider{version: "test"}, conn: conn}),
	}
	return fake, factories
}

// Changing a managed setting must update the record in place. With `org` left to default, a
// replacement would destroy first and clear all four settings at the scope for a moment.
func TestSettingsOverrideResource_ChangeIsUpdateNotReplace(t *testing.T) {
	fake, factories := newSettingsOverrideTestServer(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "unionai_settings_override" "test" {
  domain          = "development"
  project         = "research"
  service_account = "runner"
  raw_data_path   = "s3://research/raw"
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_settings_override.test", "id", "acme/development/research"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "org", "acme"),
					resource.TestCheckResourceAttr("unionai_settings_override.test", "scope", "PROJECT"),
				),
			},
			{
				Config: `
resource "unionai_settings_override" "test" {
  domain          = "development"
  project         = "research"
  service_account = "runner-2"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("unionai_settings_override.test", plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("unionai_settings_override.test", "service_account", "runner-2"),
					resource.TestCheckNoResourceAttr("unionai_settings_override.test", "raw_data_path"),
				),
			},
			// Moving to another scope is a replacement.
			{
				Config: `
resource "unionai_settings_override" "test" {
  domain          = "production"
  project         = "research"
  service_account = "runner-2"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("unionai_settings_override.test", plancheck.ResourceActionReplace),
					},
				},
			},
		},
	})

	if creates, _ := fake.writes(); creates != 2 {
		t.Errorf("expected one CreateSettings per scope (2), got %d", creates)
	}
}

func TestSettingsOverrideResource_RejectsEmptyScopeKeys(t *testing.T) {
	fake, factories := newSettingsOverrideTestServer(t)

	for name, config := range map[string]string{
		"empty domain with project": `
resource "unionai_settings_override" "test" {
  domain          = ""
  project         = "research"
  service_account = "runner"
}
`,
		"empty domain": `
resource "unionai_settings_override" "test" {
  domain          = ""
  service_account = "runner"
}
`,
		"empty project": `
resource "unionai_settings_override" "test" {
  domain          = "development"
  project         = ""
  service_account = "runner"
}
`,
		"empty org": `
resource "unionai_settings_override" "test" {
  org             = ""
  service_account = "runner"
}
`,
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config:      config,
					ExpectError: regexp.MustCompile(`string length must be at least 1`),
				}},
			})
		})
	}

	if creates, updates := fake.writes(); creates != 0 || updates != 0 {
		t.Errorf("expected no writes, got creates=%d updates=%d", creates, updates)
	}
}
