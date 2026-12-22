package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/unionai/cloud/gen/pb-go/cluster"
	"github.com/unionai/cloud/gen/pb-go/clusterpool"
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/queue"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Ensure provider defined types fully satisfy framework interfaces.
var _ resource.Resource = &ClusterPoolResource{}
var _ resource.ResourceWithImportState = &ClusterPoolResource{}
var _ resource.ResourceWithValidateConfig = &ClusterPoolResource{}

const secretStoreTypePrefix = "SECRET_STORE_TYPE_"

var (
	// clusterPoolNamePattern is the DNS label shape queues and clusters use. The API accepts
	// other names, so breaking it is a warning rather than an error.
	clusterPoolNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	objectStoreURIPattern  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://[^/]`)
)

func NewClusterPoolResource() resource.Resource {
	return &ClusterPoolResource{deleteTimeout: clusterPoolDeleteTimeout, pollInterval: clusterPoolPollInterval}
}

// ClusterPoolResource manages a cluster pool: the object store, secret store and image registry
// its member clusters share. Clusters and queues are assigned to a pool by name.
type ClusterPoolResource struct {
	conn     clusterpool.ClusterPoolServiceClient
	clusters cluster.ClusterServiceClient
	queues   queue.QueueServiceClient
	client   *providerContext

	deleteTimeout time.Duration
	pollInterval  time.Duration
}

// ClusterPoolResourceModel describes the resource data model.
type ClusterPoolResourceModel struct {
	Id                  types.String `tfsdk:"id"`
	Org                 types.String `tfsdk:"org"`
	Name                types.String `tfsdk:"name"`
	ObjectStoreURI      types.String `tfsdk:"object_store_uri"`
	ObjectStoreEndpoint types.String `tfsdk:"object_store_endpoint"`
	SecretStoreType     types.String `tfsdk:"secret_store_type"`
	SecretStoreLocator  types.String `tfsdk:"secret_store_locator"`
	ImageRegistry       types.String `tfsdk:"image_registry"`
}

func (r *ClusterPoolResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cluster_pool"
}

func (r *ClusterPoolResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		// This description is used by the documentation generator and the language server.
		MarkdownDescription: "Manages a cluster pool: the object store, secret store and image registry configuration " +
			"shared by its member clusters. Clusters and queues are assigned to a pool by name.",

		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Identifier in the form `org/name`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"org": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Organization that owns the pool. Defaults to the provider's organization. Must be the organization the API key acts in.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Pool name, unique within the organization. `default` is allowed: it is the pool clusters and queues use when they name none.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"object_store_uri": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Object store URI, including any prefix, e.g. `s3://my-bucket/prefix`.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(objectStoreURIPattern, "must be a URI with a scheme, such as s3://my-bucket/prefix"),
				},
			},
			"object_store_endpoint": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Endpoint override for S3-compatible object stores. Omit it for a cloud provider's own object store.",
			},
			"secret_store_type": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Secret store type. One of `" + strings.Join(secretStoreTypes(), "`, `") + "`.",
				Validators:          []validator.String{stringvalidator.OneOf(secretStoreTypes()...)},
			},
			"secret_store_locator": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Identifies the secret store among others of its type, e.g. `<account>:<region>` for AWS Secrets Manager.",
			},
			"image_registry": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Image registry repository (host and path) the pool's clusters push to and pull from. If omitted, " +
					"the control plane fills it in from the first member cluster that reports one.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
				// No UseStateForUnknown: a cluster can report a registry between plan and apply,
				// and the applied value would then not match the planned one.
			},
		},
	}
}

func (r *ClusterPoolResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	// Prevent panic if the provider has not been configured.
	if req.ProviderData == nil {
		return
	}

	client, ok := req.ProviderData.(*providerContext)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerContext, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)
		return
	}

	r.conn = clusterpool.NewClusterPoolServiceClient(client.conn)
	r.clusters = cluster.NewClusterServiceClient(client.conn)
	r.queues = queue.NewQueueServiceClient(client.conn)
	r.client = client
}

func (r *ClusterPoolResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data ClusterPoolResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() || data.Name.IsUnknown() || data.Name.IsNull() {
		return
	}

	name := data.Name.ValueString()
	switch {
	case name == "" || strings.Contains(name, "/"):
		resp.Diagnostics.AddAttributeError(
			path.Root("name"),
			"Invalid cluster pool name",
			fmt.Sprintf("A cluster pool name cannot be empty or contain \"/\", got %q.", name),
		)
	case !clusterPoolNamePattern.MatchString(name):
		resp.Diagnostics.AddAttributeWarning(
			path.Root("name"),
			"Unusual cluster pool name",
			fmt.Sprintf("%q is not a DNS label (at most 63 lowercase letters, digits and hyphens, starting and ending "+
				"with a letter or digit). The control plane accepts it, but it may not be usable wherever a pool is "+
				"referenced, and a pool cannot be renamed.", name),
		)
	}
}

func (r *ClusterPoolResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data ClusterPoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.Org.IsNull() || data.Org.IsUnknown() {
		data.Org = types.StringValue(r.client.org)
	}
	org, name := data.Org.ValueString(), data.Name.ValueString()
	resp.Diagnostics.Append(r.client.checkOrgAllowed(org)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(r.checkCallerOrg(ctx, "create", org, name)...)
	if resp.Diagnostics.HasError() {
		return
	}

	config := &common.ClusterPoolConfig{}
	data.applyTo(config)
	createRequest := &clusterpool.CreateRequest{
		ClusterPool: &clusterpool.ClusterPool{Id: clusterPoolId(org, name), Config: config},
	}
	tflog.Debug(ctx, "Create cluster pool request", map[string]interface{}{
		"cluster_pool(create)": createRequest,
	})
	if _, err := r.conn.Create(ctx, createRequest); err != nil {
		if status.Code(err) == codes.AlreadyExists {
			importID := name
			if org != r.client.org {
				importID = org + "/" + name
			}
			resp.Diagnostics.AddError(
				"Cluster pool already exists",
				fmt.Sprintf(
					"A cluster pool named %q already exists in organization %q.\n\n"+
						"To manage it with Terraform (for example one created with `flyte create cluster-pool`), import it:\n\n"+
						"  terraform import unionai_cluster_pool.example %s\n\n"+
						"A deleted pool keeps its name reserved. If the pool was deleted, restore it first with "+
						"`flyte undelete cluster-pool %s`, then import it.\n\n%s",
					name, org, importID, name, err,
				),
			)
			return
		}
		resp.Diagnostics.Append(clusterPoolError("create", org, name, err))
		return
	}

	// Create returns nothing, so read the pool back to confirm where it landed.
	got, err := r.readBack(ctx, org, name)
	if err != nil {
		// The pool exists now. Save what was sent so the next apply refreshes it rather than
		// creating it again and failing with "already exists".
		data.fromConfig(org, name, config)
		resp.Diagnostics.AddWarning(
			"Cluster pool created, but reading it back failed",
			fmt.Sprintf("Cluster pool %q in organization %q was created, but reading it back failed: %s\n\n"+
				"It is saved in state; the next plan or refresh reads it again. If that reports an organization mismatch, "+
				"the API key acts in a different organization and the pool was created there.", name, org, err),
		)
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
		return
	}
	if actual := got.GetClusterPool().GetId().GetOrganization(); actual != org {
		resp.Diagnostics.AddError(
			"Cluster pool created in another organization",
			fmt.Sprintf("The control plane created cluster pool %q in organization %q, the one the API key acts in, "+
				"not in %q. The pool is not in Terraform state.\n\n"+
				"Set the organization to %q, then import the pool as %s/%s.", name, actual, org, actual, actual, name),
		)
		return
	}
	data.fromConfig(org, name, got.GetClusterPool().GetConfig())
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *ClusterPoolResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data ClusterPoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	org, name := data.Org.ValueString(), data.Name.ValueString()
	pool, diags := r.get(ctx, org, name)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Get hides soft-deleted pools, so a deleted pool reads as gone.
	if pool == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	data.fromConfig(org, name, pool.GetConfig())
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *ClusterPoolResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data ClusterPoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	org, name := data.Org.ValueString(), data.Name.ValueString()
	pool, diags := r.get(ctx, org, name)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if pool == nil {
		resp.Diagnostics.AddError(
			"Cluster pool not found",
			fmt.Sprintf("Cluster pool %q in organization %q was deleted outside Terraform.", name, org),
		)
		return
	}

	// Update replaces the whole config, so start from the stored one: fields this resource does
	// not manage are kept, including ones newer than the provider's copy of the API.
	config := &common.ClusterPoolConfig{}
	if stored := pool.GetConfig(); stored != nil {
		config = proto.Clone(stored).(*common.ClusterPoolConfig)
	}
	data.applyTo(config)
	updateRequest := &clusterpool.UpdateRequest{
		ClusterPool: &clusterpool.ClusterPool{Id: clusterPoolId(org, name), Config: config},
	}
	tflog.Debug(ctx, "Update cluster pool request", map[string]interface{}{
		"cluster_pool(update)": updateRequest,
	})
	if _, err := r.conn.Update(ctx, updateRequest); err != nil {
		resp.Diagnostics.Append(clusterPoolError("update", org, name, err))
		return
	}

	// The stored config is now exactly what was sent, so there is nothing to read back.
	data.fromConfig(org, name, config)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Delete soft-deletes the pool, first waiting for members that are being deleted. The control
// plane refuses while live clusters or queues are assigned to it, and keeps the name reserved
// afterwards.
func (r *ClusterPoolResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data ClusterPoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Read first: the delete itself does not report which organization it acted on.
	org, name := data.Org.ValueString(), data.Name.ValueString()
	pool, diags := r.get(ctx, org, name)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() || pool == nil {
		return
	}

	resp.Diagnostics.Append(r.deletePool(ctx, org, name)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.AddWarning(
		"Cluster pool soft-deleted",
		fmt.Sprintf(
			"Cluster pool %q in organization %q was soft-deleted. Its name stays reserved: applying the same "+
				"configuration again fails with \"already exists\" until the pool is restored with "+
				"`flyte undelete cluster-pool %s` and imported.",
			name, org, name,
		),
	)
}

// ImportState accepts `org/name`, or a bare pool name in the provider's organization.
func (r *ClusterPoolResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	org, name := r.client.org, req.ID
	if before, after, found := strings.Cut(req.ID, "/"); found {
		org, name = before, after
	}
	if org == "" || name == "" || strings.Contains(name, "/") {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("Expected `org/name` or `name`, got %q.", req.ID),
		)
		return
	}
	resp.Diagnostics.Append(r.client.checkOrgAllowed(org)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), org+"/"+name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("org"), org)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
}

// get reads a pool, returning nil if it does not exist. The control plane acts on the caller's
// organization and ignores the one in the request, so a pool that comes back under a different
// organization is an error rather than the pool that was asked for.
func (r *ClusterPoolResource) get(ctx context.Context, org, name string) (*clusterpool.ClusterPool, diag.Diagnostics) {
	diags := r.client.checkOrgAllowed(org)
	if diags.HasError() {
		return nil, diags
	}
	got, err := r.conn.Get(ctx, &clusterpool.GetRequest{Id: clusterPoolId(org, name)})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			// It may only be missing from the caller's organization, not from org. Treating that
			// as deleted would drop a pool that still exists from state.
			return nil, r.checkCallerOrg(ctx, "read", org, name)
		}
		diags.Append(clusterPoolError("read", org, name, err))
		return nil, diags
	}
	if actual := got.GetClusterPool().GetId().GetOrganization(); actual != org {
		diags.Append(clusterPoolOrgMismatch(org, name, actual))
		return nil, diags
	}
	return got.GetClusterPool(), diags
}

// readBackAttempts bounds the reads after a create.
const readBackAttempts = 3

// readBack reads a pool that was just created, retrying errors that may pass: this is the only
// check of where the first pool in an organization landed.
func (r *ClusterPoolResource) readBack(ctx context.Context, org, name string) (*clusterpool.GetResponse, error) {
	for attempt := 1; ; attempt++ {
		got, err := r.conn.Get(ctx, &clusterpool.GetRequest{Id: clusterPoolId(org, name)})
		if err == nil || !isTransient(err) || attempt == readBackAttempts {
			return got, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(r.pollInterval):
		}
	}
}

// checkCallerOrg fails when the control plane acts in a different organization than org. The only
// sign of the caller's organization is on the pools it already has, so this cannot tell for an
// organization without any; Create checks again on the created pool.
func (r *ClusterPoolResource) checkCallerOrg(ctx context.Context, action, org, name string) diag.Diagnostics {
	var diags diag.Diagnostics
	listed, err := r.conn.List(ctx, &clusterpool.ListRequest{
		Organization: org,
		Request:      &common.ListRequest{Limit: 1},
	})
	if err != nil {
		diags.Append(clusterPoolError(action, org, name, err))
		return diags
	}
	for _, pool := range listed.GetClusterPools() {
		if actual := pool.GetId().GetOrganization(); actual != org {
			diags.Append(clusterPoolOrgMismatch(org, name, actual))
			return diags
		}
	}
	return diags
}

func clusterPoolId(org, name string) *common.ClusterPoolIdentifier {
	return &common.ClusterPoolIdentifier{Organization: org, Name: name}
}

// secretStoreTypes lists the accepted secret store types, spelled as `flyte create cluster-pool`
// spells them.
func secretStoreTypes() []string {
	values := make([]int32, 0, len(common.SecretStore_SecretStoreType_name))
	for value := range common.SecretStore_SecretStoreType_name {
		if value != int32(common.SecretStore_SECRET_STORE_TYPE_UNSPECIFIED) {
			values = append(values, value)
		}
	}
	slices.Sort(values)
	names := make([]string, 0, len(values))
	for _, value := range values {
		names = append(names, strings.TrimPrefix(common.SecretStore_SecretStoreType_name[value], secretStoreTypePrefix))
	}
	return names
}

// applyTo writes the managed attributes over config and leaves everything else in it alone.
func (data *ClusterPoolResourceModel) applyTo(config *common.ClusterPoolConfig) {
	if config.ObjectStoreRef == nil {
		config.ObjectStoreRef = &common.ObjectStoreRef{}
	}
	config.ObjectStoreRef.Uri = data.ObjectStoreURI.ValueString()
	config.ObjectStoreRef.Endpoint = data.ObjectStoreEndpoint.ValueString()

	if config.SecretStore == nil {
		config.SecretStore = &common.SecretStore{}
	}
	config.SecretStore.Type = common.SecretStore_SecretStoreType(
		common.SecretStore_SecretStoreType_value[secretStoreTypePrefix+data.SecretStoreType.ValueString()])
	config.SecretStore.Locator = data.SecretStoreLocator.ValueString()

	// Unknown means the configuration leaves the registry to the control plane.
	if registry := data.ImageRegistry.ValueString(); registry != "" {
		if config.ImageRegistry == nil {
			config.ImageRegistry = &common.ImageRegistry{}
		}
		config.ImageRegistry.Locator = registry
	}
}

// fromConfig copies a pool's config over the model. A pool created on demand by the control
// plane has no config until a cluster reports one, so every part of it may be missing.
func (data *ClusterPoolResourceModel) fromConfig(org, name string, config *common.ClusterPoolConfig) {
	data.Id = types.StringValue(org + "/" + name)
	data.Org = types.StringValue(org)
	data.Name = types.StringValue(name)
	data.ObjectStoreURI = stringOrNull(config.GetObjectStoreRef().GetUri())
	data.ObjectStoreEndpoint = optionalString(data.ObjectStoreEndpoint, config.GetObjectStoreRef().GetEndpoint())
	data.SecretStoreType = types.StringNull()
	if storeType := config.GetSecretStore().GetType(); storeType != common.SecretStore_SECRET_STORE_TYPE_UNSPECIFIED {
		data.SecretStoreType = types.StringValue(strings.TrimPrefix(storeType.String(), secretStoreTypePrefix))
	}
	data.SecretStoreLocator = optionalString(data.SecretStoreLocator, config.GetSecretStore().GetLocator())
	data.ImageRegistry = stringOrNull(config.GetImageRegistry().GetLocator())
}

// optionalString converts a value the API leaves empty when unset. An empty string in the
// configuration means the same as omitting the attribute, so it is kept as written.
func optionalString(current types.String, value string) types.String {
	if value == "" && !current.IsNull() && !current.IsUnknown() && current.ValueString() == "" {
		return current
	}
	return stringOrNull(value)
}

func clusterPoolOrgMismatch(org, name, actual string) diag.Diagnostic {
	return diag.NewErrorDiagnostic(
		"Organization mismatch",
		fmt.Sprintf("Cluster pool %q targets organization %q, but the control plane resolved it in organization %q. "+
			"Cluster pools always belong to the organization the API key acts in. Set `org` on the provider or the "+
			"resource to that organization, or use an API key for %q.", name, org, actual, org),
	)
}

// clusterPoolError turns the API's refusals into errors that say what to do about them.
func clusterPoolError(action, org, name string, err error) diag.Diagnostic {
	switch status.Code(err) {
	case codes.PermissionDenied:
		return diag.NewErrorDiagnostic(
			"Not permitted to manage cluster pool",
			fmt.Sprintf("The control plane refused to %s cluster pool %q in organization %q. Managing pools needs "+
				"permission to view and manage clusters on the organization.\n\n%s", action, name, org, err),
		)
	case codes.InvalidArgument:
		return diag.NewErrorDiagnostic(
			"Invalid cluster pool",
			fmt.Sprintf("The control plane rejected the request to %s cluster pool %q: %s", action, name, err),
		)
	default:
		return diag.NewErrorDiagnostic(
			"Client Error",
			fmt.Sprintf("Unable to %s cluster pool %q in organization %q, got error: %s", action, name, org, err),
		)
	}
}
