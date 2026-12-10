package provider

import (
	"context"
	"crypto/tls"
	"os"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Ensure UnionProvider satisfies various provider interfaces.
var _ provider.Provider = &UnionaiProvider{}

// UnionaiProvider defines the provider implementation.
type UnionaiProvider struct {
	version string
}

// UnionaiProviderModel describes the provider data model.
type UnionaiProviderModel struct {
	ApiKey      types.String `tfsdk:"api_key"`
	Org         types.String `tfsdk:"org"`
	AllowedOrgs types.Set    `tfsdk:"allowed_orgs"`
}

type providerContext struct {
	conn        *grpc.ClientConn
	org         string
	host        string
	assignments *identityAssignmentCache
	// allowedOrgs is the provider's allowed_orgs. Empty allows any organization.
	allowedOrgs []string
}

// checkOrgAllowed refuses an organization outside allowed_orgs. Resources that accept an org
// override call it so the override cannot reach past the allowlist.
func (c *providerContext) checkOrgAllowed(org string) diag.Diagnostics {
	var diags diag.Diagnostics
	if len(c.allowedOrgs) == 0 || slices.Contains(c.allowedOrgs, org) {
		return diags
	}
	diags.AddError(
		"Union.ai org is not allowed",
		"Union.ai org "+org+" is not allowed. Please add it to allowed_orgs or UNIONAI_ALLOWED_ORGS.",
	)
	return diags
}

func (p *UnionaiProvider) Metadata(ctx context.Context, req provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "unionai"
	resp.Version = p.version
}

func (p *UnionaiProvider) Schema(ctx context.Context, req provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				MarkdownDescription: "Unionai API key",
				Optional:            true, // they can be specified by UNIONAI_API_KEY
				Sensitive:           true,
			},
			"org": schema.StringAttribute{
				MarkdownDescription: "Union.ai organization name. If set, this takes precedence over the organization encoded in the API key or inferred from the API key host. Use this when the control plane's organization name differs from the URL it is served from.",
				Optional:            true,
			},
			"allowed_orgs": schema.SetAttribute{
				MarkdownDescription: "Unionai allowed orgs",
				Optional:            true, // they can be specified by UNIONAI_ALLOWED_ORGS
				ElementType:         types.StringType,
			},
		},
	}
}

func (p *UnionaiProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data UnionaiProviderModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)

	if resp.Diagnostics.HasError() {
		return
	}

	apiKey := os.Getenv("UNIONAI_API_KEY")
	if apiKey == "" {
		apiKey = data.ApiKey.ValueString()
	}
	if apiKey == "" {
		resp.Diagnostics.AddError(
			"Union.ai api_key is required",
			"Union.ai api_key can be specified by UNIONAI_API_KEY or api_key attribute.",
		)
		return
	}

	// Get OAuth2 token source using Union auth metadata where available.
	apiTokenConfig, err := GetApiToken(apiKey)
	if err != nil {
		resp.Diagnostics.AddError("Failed to get OAuth2 token", err.Error())
		return
	}
	if data.Org.ValueString() != "" {
		apiTokenConfig.Org = data.Org.ValueString()
	}

	// Create gRPC connection with OAuth2 credentials
	conn, err := grpc.NewClient(
		apiTokenConfig.Host,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{})),
		grpc.WithPerRPCCredentials(NewTokenSourceCredentials(apiTokenConfig.TokenSource, apiTokenConfig.AuthorizationMetadataKey)),
	)
	if err != nil {
		resp.Diagnostics.AddError("Failed to connect to Unionai host", err.Error())
		return
	}

	client := &providerContext{
		conn:        conn,
		org:         apiTokenConfig.Org,
		host:        apiTokenConfig.Host,
		assignments: newIdentityAssignmentCache(),
		allowedOrgs: resolveAllowedOrgs(data.AllowedOrgs, os.Getenv("UNIONAI_ALLOWED_ORGS")),
	}
	resp.DataSourceData = client
	resp.ResourceData = client

	// Check if our org is allowed
	resp.Diagnostics.Append(client.checkOrgAllowed(client.org)...)
}

func resolveAllowedOrgs(configured types.Set, env string) []string {
	if !configured.IsNull() {
		orgs := make([]string, 0, len(configured.Elements()))
		for _, org := range configured.Elements() {
			orgs = append(orgs, org.(types.String).ValueString())
		}
		return orgs
	}
	if env == "" {
		return nil
	}
	var orgs []string
	for _, part := range strings.Split(env, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			orgs = append(orgs, trimmed)
		}
	}
	return orgs
}

func (p *UnionaiProvider) Resources(ctx context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewProjectResource,
		NewUserResource,
		NewUserAccessResource,
		NewRoleResource,
		NewPolicyResource,
		NewApiKeyResource,
		NewAppResource,
		NewAppAccessResource,
		NewTaskEnvironmentResource,
		NewProjectDomainAttributesResource,
		NewQueueResource,
		NewSettingsOverrideResource,
		NewNodeGroupsResource,
		NewDeploymentValuesResource,
	}
}

func (p *UnionaiProvider) DataSources(ctx context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewProjectDataSource,
		NewUserDataSource,
		NewUserAccessDataSource,
		NewRoleDataSource,
		NewPolicyDataSource,
		NewApiKeyDataSource,
		NewAppDataSource,
		NewAppAccessDataSource,
		NewDataplaneDataSource,
		NewDataplanesDataSource,
		NewControlplaneDataSource,
		NewQueueDataSource,
		NewNodeGroupsDataSource,
	}
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &UnionaiProvider{
			version: version,
		}
	}
}
