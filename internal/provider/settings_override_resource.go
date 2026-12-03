package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
)

var _ resource.Resource = &SettingsOverrideResource{}
var _ resource.ResourceWithImportState = &SettingsOverrideResource{}
var _ resource.ResourceWithValidateConfig = &SettingsOverrideResource{}

func NewSettingsOverrideResource() resource.Resource {
	return &SettingsOverrideResource{}
}

// SettingsOverrideResource manages a fixed set of settings at one scope via
// flyteidl2 SettingsService. Scope follows the service's own rule and is implied
// by which key fields are set: org only, org+domain, or org+domain+project.
//
// The service stores one record per scope and UpdateSettings replaces that record
// whole, so every write here is read-modify-write: the stored record is fetched,
// only the attributes in this schema are changed, and the result is written back.
// Settings this resource does not model (task resources, labels, environment
// variables, ...) are left exactly as they were. A managed attribute left unset
// inherits from the parent scope.
//
// Distinct from unionai_project_domain_attributes, which writes v1 Admin
// cluster-resource attributes.
type SettingsOverrideResource struct {
	conn settings.SettingsServiceClient
	ctx  *providerContext
}

type SettingsOverrideResourceModel struct {
	Id      types.String `tfsdk:"id"`
	Org     types.String `tfsdk:"org"`
	Domain  types.String `tfsdk:"domain"`
	Project types.String `tfsdk:"project"`
	Scope   types.String `tfsdk:"scope"`

	RunBaseDir     types.String `tfsdk:"run_base_dir"`
	DefaultQueue   types.String `tfsdk:"default_queue"`
	RawDataPath    types.String `tfsdk:"raw_data_path"`
	ServiceAccount types.String `tfsdk:"service_account"`
}

func (r *SettingsOverrideResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_settings_override"
}

// scopeKeys identify the scope level; changing one moves the record to a
// different scope rather than editing it in place.
func scopeKeyAttr(desc string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:            true,
		MarkdownDescription: desc,
		PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
		Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
	}
}

func (r *SettingsOverrideResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages `default_queue`, `run_base_dir`, `raw_data_path` and `service_account` at one settings scope. " +
			"Scope is implied by which fields are set: none (org), `domain`, or `domain` + `project`. " +
			"Attributes left unset inherit from the parent scope. " +
			"Other settings stored at the same scope are not touched.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Identifier: <org>[/<domain>[/<project>]].",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"org": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "Organization. Defaults to the provider's organization, and must match the organization the provider is authenticated to.",
				// UseStateForUnknown has to come first. When org is left to default, any change
				// to the resource makes the planned org unknown; RequiresReplace would then see
				// it differ from the state and replace the resource instead of updating it.
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"domain":  scopeKeyAttr("Domain, e.g. development. Omit for org scope."),
			"project": scopeKeyAttr("Project name. Requires `domain`. Omit for org or domain scope."),
			"scope": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Resolved scope level: ORG, DOMAIN or PROJECT.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"run_base_dir": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Base location for run metadata such as inputs and outputs (e.g. gs://my-bucket/prefix).",
			},
			"default_queue": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Default queue for task runs. The queue must exist and be active.",
			},
			"raw_data_path": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Base path for raw data storage (e.g. gs://my-bucket/prefix).",
			},
			"service_account": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Kubernetes service account for task pods.",
			},
		},
	}
}

// ValidateConfig rejects a project without a domain: the service infers scope
// from the key, so such a key would silently resolve to org scope.
func (r *SettingsOverrideResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var data SettingsOverrideResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !data.Project.IsNull() && !data.Project.IsUnknown() && data.Domain.IsNull() {
		resp.Diagnostics.AddAttributeError(
			path.Root("project"),
			"project requires domain",
			"Settings scope is inferred from the key: a project-scoped override must also set domain.",
		)
	}
}

func (r *SettingsOverrideResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	client, ok := req.ProviderData.(*providerContext)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerContext, got: %T.", req.ProviderData),
		)
		return
	}
	r.ctx = client
	r.conn = settings.NewSettingsServiceClient(client.conn)
}

func (r *SettingsOverrideResource) key(data *SettingsOverrideResourceModel) *settings.SettingsKey {
	org := data.Org.ValueString()
	if org == "" {
		org = r.ctx.org
	}
	return &settings.SettingsKey{
		Org:     org,
		Domain:  data.Domain.ValueString(),
		Project: data.Project.ValueString(),
	}
}

func scopeOf(key *settings.SettingsKey) string {
	switch {
	case key.GetProject() != "":
		return "PROJECT"
	case key.GetDomain() != "":
		return "DOMAIN"
	default:
		return "ORG"
	}
}

func idOf(key *settings.SettingsKey) string {
	parts := []string{key.GetOrg()}
	if key.GetDomain() != "" {
		parts = append(parts, key.GetDomain())
	}
	if key.GetProject() != "" {
		parts = append(parts, key.GetProject())
	}
	return strings.Join(parts, "/")
}

// sameScope compares the scope part of two keys. The org is left out on purpose:
// the service stamps every key with the caller's org, and record checks that
// separately.
func sameScope(a, b *settings.SettingsKey) bool {
	return a.GetDomain() == b.GetDomain() && a.GetProject() == b.GetProject()
}

func str(v types.String) *settings.StringSetting {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return &settings.StringSetting{
		State:       settings.SettingState_SETTING_STATE_VALUE,
		StringValue: v.ValueString(),
	}
}

func readStr(s *settings.StringSetting) types.String {
	if s == nil || s.GetState() != settings.SettingState_SETTING_STATE_VALUE {
		return types.StringNull()
	}
	return types.StringValue(s.GetStringValue())
}

// applyManaged returns a copy of stored with the managed attributes set from
// data and everything else untouched. A null attribute clears the stored value,
// which makes the setting inherit from the parent scope. stored may be nil.
func applyManaged(stored *settings.Settings, data *SettingsOverrideResourceModel) *settings.Settings {
	out := &settings.Settings{}
	if stored != nil {
		out = proto.Clone(stored).(*settings.Settings)
	}
	if out.Run == nil {
		out.Run = &settings.RunSettings{}
	}
	if out.Storage == nil {
		out.Storage = &settings.StorageSettings{}
	}
	if out.Security == nil {
		out.Security = &settings.SecuritySettings{}
	}
	out.Run.DefaultQueue = str(data.DefaultQueue)
	out.Run.RunBaseDir = str(data.RunBaseDir)
	out.Storage.RawDataPath = str(data.RawDataPath)
	out.Security.ServiceAccount = str(data.ServiceAccount)
	return out
}

// readManaged copies the managed attributes from stored into data.
func readManaged(stored *settings.Settings, data *SettingsOverrideResourceModel) {
	data.DefaultQueue = readStr(stored.GetRun().GetDefaultQueue())
	data.RunBaseDir = readStr(stored.GetRun().GetRunBaseDir())
	data.RawDataPath = readStr(stored.GetStorage().GetRawDataPath())
	data.ServiceAccount = readStr(stored.GetSecurity().GetServiceAccount())
}

// record returns the stored settings at exactly this scope, with its version.
// GetSettingsForEdit returns one record per level without applying inheritance,
// so picking the level for this scope keeps parent-scope values out of state.
// Version 0 means no record exists at this scope yet.
//
// The service acts on the caller's org and ignores the org in the request key,
// so a record that comes back under a different org is an error rather than a
// silent write to the wrong organization.
func (r *SettingsOverrideResource) record(ctx context.Context, key *settings.SettingsKey) (uint64, *settings.Settings, error) {
	resp, err := r.conn.GetSettingsForEdit(ctx, &settings.GetSettingsForEditRequest{Key: key})
	if err != nil {
		return 0, nil, err
	}
	for _, lvl := range resp.GetLevels() {
		if !sameScope(lvl.GetKey(), key) {
			continue
		}
		if got := lvl.GetKey().GetOrg(); got != "" && got != key.GetOrg() {
			return 0, nil, fmt.Errorf("settings service resolved org %q, but the resource targets org %q", got, key.GetOrg())
		}
		return lvl.GetVersion(), lvl.GetSettings(), nil
	}
	return 0, nil, nil
}

// writeAttempts bounds the retries when another writer (the console, the CLI,
// another Terraform run) updates the same scope between the read and the write.
const writeAttempts = 3

// write reads the stored record, lets change produce the record to store, and
// writes it back at the version it was read at. It retries on a version conflict.
// change returning nil means there is nothing to write.
func (r *SettingsOverrideResource) write(ctx context.Context, key *settings.SettingsKey, change func(version uint64, stored *settings.Settings) *settings.Settings) error {
	var err error
	for attempt := 0; attempt < writeAttempts; attempt++ {
		var version uint64
		var stored *settings.Settings
		version, stored, err = r.record(ctx, key)
		if err != nil {
			return err
		}
		payload := change(version, stored)
		if payload == nil {
			return nil
		}
		if version == 0 {
			_, err = r.conn.CreateSettings(ctx, &settings.CreateSettingsRequest{Key: key, Settings: payload})
		} else {
			_, err = r.conn.UpdateSettings(ctx, &settings.UpdateSettingsRequest{Key: key, Settings: payload, Version: version})
		}
		if !isWriteConflict(err) {
			return err
		}
	}
	return err
}

// isWriteConflict reports whether err means another writer got in between the
// read and the write. Union's control plane answers a stale version with
// Aborted and open-source Flyte answers it with FailedPrecondition; both answer
// a create that lost the race with AlreadyExists. Union also uses
// FailedPrecondition for a default queue that is not active, which is retried
// needlessly and then returned as the error it is.
func isWriteConflict(err error) bool {
	switch status.Code(err) {
	case codes.Aborted, codes.FailedPrecondition, codes.AlreadyExists:
		return true
	}
	return false
}

// overridden reports whether a setting is stored at this scope. Both a value
// and an explicit UNSET count: UNSET stops the setting inheriting from the
// parent scope just as a value does.
func overridden(s *settings.StringSetting) bool {
	return s != nil && s.GetState() != settings.SettingState_SETTING_STATE_INHERIT
}

// anyManagedOverridden reports whether any managed attribute is stored at this scope.
func anyManagedOverridden(stored *settings.Settings) bool {
	return overridden(stored.GetRun().GetDefaultQueue()) ||
		overridden(stored.GetRun().GetRunBaseDir()) ||
		overridden(stored.GetStorage().GetRawDataPath()) ||
		overridden(stored.GetSecurity().GetServiceAccount())
}

func (r *SettingsOverrideResource) upsert(ctx context.Context, key *settings.SettingsKey, data *SettingsOverrideResourceModel) error {
	return r.write(ctx, key, func(_ uint64, stored *settings.Settings) *settings.Settings {
		return applyManaged(stored, data)
	})
}

func (r *SettingsOverrideResource) stamp(data *SettingsOverrideResourceModel, key *settings.SettingsKey) {
	data.Org = types.StringValue(key.GetOrg())
	data.Scope = types.StringValue(scopeOf(key))
	data.Id = types.StringValue(idOf(key))
}

// scopeKey builds the settings key for data and checks its org against the
// provider's allowed_orgs.
func (r *SettingsOverrideResource) scopeKey(data *SettingsOverrideResourceModel) (*settings.SettingsKey, diag.Diagnostics) {
	key := r.key(data)
	return key, r.ctx.checkOrgAllowed(key.GetOrg())
}

func (r *SettingsOverrideResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data SettingsOverrideResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, diags := r.scopeKey(&data)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.upsert(ctx, key, &data); err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to set settings override: %s", err))
		return
	}
	r.stamp(&data, key)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *SettingsOverrideResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data SettingsOverrideResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, diags := r.scopeKey(&data)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	version, stored, err := r.record(ctx, key)
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to read settings override: %s", err))
		return
	}
	// The service returns a filled-in record even for a scope with nothing
	// stored, so the version is what tells the two apart.
	if version == 0 {
		resp.State.RemoveResource(ctx)
		return
	}
	readManaged(stored, &data)
	r.stamp(&data, key)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *SettingsOverrideResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data SettingsOverrideResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, diags := r.scopeKey(&data)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.upsert(ctx, key, &data); err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to update settings override: %s", err))
		return
	}
	r.stamp(&data, key)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Delete clears the managed attributes at this scope so they inherit from the
// parent again. Other settings stored at the scope stay, and so does the record:
// SettingsService has no delete RPC.
func (r *SettingsOverrideResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data SettingsOverrideResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	key, diags := r.scopeKey(&data)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.write(ctx, key, func(version uint64, stored *settings.Settings) *settings.Settings {
		if version == 0 || !anyManagedOverridden(stored) {
			return nil
		}
		return applyManaged(stored, &SettingsOverrideResourceModel{})
	})
	if err != nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("Unable to clear settings override: %s", err))
	}
}

// ImportState accepts "<org>", "<org>/<domain>" or "<org>/<domain>/<project>".
// The scope keys must be set explicitly because Read rebuilds the settings key
// from them rather than from the opaque id.
func (r *SettingsOverrideResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	// An empty part would resolve to a broader scope than the ID names: "acme/" would import
	// the organization scope, and a later destroy would clear it.
	if len(parts) > 3 || slices.Contains(parts, "") {
		resp.Diagnostics.AddError(
			"Invalid import ID",
			fmt.Sprintf("Expected \"<org>[/<domain>[/<project>]]\", got %q.", req.ID),
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("org"), parts[0])...)
	if len(parts) > 1 {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("domain"), parts[1])...)
	}
	if len(parts) > 2 {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), parts[2])...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}
