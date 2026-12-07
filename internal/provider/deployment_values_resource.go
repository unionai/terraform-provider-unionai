package provider

import (
	"bytes"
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
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	_ resource.ResourceWithConfigure      = (*deploymentValuesResource)(nil)
	_ resource.ResourceWithValidateConfig = (*deploymentValuesResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*deploymentValuesResource)(nil)
	_ resource.ResourceWithImportState    = (*deploymentValuesResource)(nil)
)

const fleetImportModeKey = "import_mode"

type deploymentValuesResource struct {
	provider *providerContext
	fleet    fleet.FleetServiceClient
}

type deploymentValuesModel struct {
	ID         types.String           `tfsdk:"id"`
	Org        types.String           `tfsdk:"org"`
	Cluster    types.String           `tfsdk:"cluster"`
	View       types.String           `tfsdk:"view"`
	ValuesYAML fleetYAMLDocumentValue `tfsdk:"values_yaml"`
	Edits      types.List             `tfsdk:"edit"`
	deploymentValuesRevisionMetadata
}

func NewDeploymentValuesResource() resource.Resource {
	return &deploymentValuesResource{}
}

func (r *deploymentValuesResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_deployment_values"
}

func (r *deploymentValuesResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages deployment values for an existing Fleet-managed cluster.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The deployment identifier in org/cluster format.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"org": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				MarkdownDescription: "The deployment's organization. Defaults to the provider's organization.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplace()},
			},
			"cluster": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The name of an existing Fleet-managed cluster.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"view": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "The values view for the document. FLEET_VALUES is the default. FULL_VALUES includes chart defaults.",
				Validators:          []validator.String{stringvalidator.OneOf(fleetValuesView, fleetFullValuesView)},
			},
			"values_yaml": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				CustomType:          fleetYAMLDocumentType{},
				MarkdownDescription: "The desired values as one YAML document. Required for document mode.",
			},
			"revision":                  schema.Int64Attribute{Computed: true, MarkdownDescription: "The Fleet deployment revision."},
			"revision_state":            schema.StringAttribute{Computed: true, MarkdownDescription: "The state of the Fleet deployment revision."},
			"revision_cause":            schema.StringAttribute{Computed: true, MarkdownDescription: "The cause of the Fleet deployment revision."},
			"values_fingerprint":        schema.StringAttribute{Computed: true, MarkdownDescription: "The server fingerprint of the rendered values."},
			"intent_fingerprint":        schema.StringAttribute{Computed: true, MarkdownDescription: "The server fingerprint of the retained edits."},
			"values_render_state":       schema.StringAttribute{Computed: true, MarkdownDescription: "The render state of the values."},
			"values_render_reason_code": schema.StringAttribute{Computed: true, MarkdownDescription: "The public reason code for a render failure."},
			"values_render_message":     schema.StringAttribute{Computed: true, MarkdownDescription: "The public message for a render failure."},
			"lifecycle_message":         schema.StringAttribute{Computed: true, MarkdownDescription: "The lifecycle message for the revision."},
			"chart_name":                schema.StringAttribute{Computed: true, MarkdownDescription: "The name of the deployment chart."},
			"chart_version":             schema.StringAttribute{Computed: true, MarkdownDescription: "The version of the deployment chart."},
			"user_edit_paths": schema.ListAttribute{
				Computed:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "The paths owned by retained user edits.",
			},
		},
		Blocks: map[string]schema.Block{"edit": deploymentValuesEditBlock()},
	}
}

func (r *deploymentValuesResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	p, ok := req.ProviderData.(*providerContext)
	if !ok {
		resp.Diagnostics.AddError("Unexpected resource configure type", fmt.Sprintf("Expected *providerContext, got %T.", req.ProviderData))
		return
	}
	r.provider = p
	r.fleet = fleet.NewFleetServiceClient(p.conn)
}

func (r *deploymentValuesResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config deploymentValuesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if !resp.Diagnostics.HasError() {
		config.valuesUpdate(ctx, false, &resp.Diagnostics)
	}
}

func (model deploymentValuesModel) valuesUpdate(ctx context.Context, requireKnown bool, diags *diag.Diagnostics) *fleet.UpdateDeploymentValuesRequest {
	values := model.ValuesYAML
	if requireKnown {
		edits, err := model.Edits.ToTerraformValue(ctx)
		if err != nil || !edits.IsFullyKnown() || values.IsUnknown() || model.View.IsUnknown() {
			diags.AddError("Unknown deployment values configuration", "Resolve values_yaml, view, and edit block inputs before saving deployment values.")
			return nil
		}
	}
	if len(model.Edits.Elements()) != 0 {
		if !values.IsNull() && !values.IsUnknown() {
			diags.AddAttributeError(path.Root("values_yaml"), "Conflicting deployment values modes", "Configure values_yaml or edit blocks.")
		}
		if !model.View.IsNull() && !model.View.IsUnknown() {
			diags.AddAttributeError(path.Root("view"), "View requires document mode", "Set view only when using values_yaml.")
		}
		return &fleet.UpdateDeploymentValuesRequest{
			Change: &fleet.UpdateDeploymentValuesRequest_Edits{Edits: &fleet.EditsChange{
				Edits: fleetEditsFromConfig(ctx, model.Edits, diags),
			}},
		}
	}
	if values.IsUnknown() {
		return nil
	}
	if values.IsNull() {
		if !model.Edits.IsUnknown() {
			diags.AddAttributeError(path.Root("values_yaml"), "Deployment values YAML required", "Provide a YAML document in values_yaml or configure at least one edit block.")
		}
		return nil
	}
	if _, err := canonicalizeValuesDocument([]byte(values.ValueString())); err != nil {
		diags.AddAttributeError(path.Root("values_yaml"), "Invalid deployment values YAML", err.Error())
	}
	return &fleet.UpdateDeploymentValuesRequest{
		Change: &fleet.UpdateDeploymentValuesRequest_Document{Document: &fleet.DocumentChange{
			View:       protoFleetValuesView(model.View),
			ValuesYaml: values.ValueString(),
		}},
	}
}

func (r *deploymentValuesResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var state, plan deploymentValuesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if sameFleetValuesView(plan.View, state.View) && !plan.ValuesYAML.IsNull() && !plan.ValuesYAML.IsUnknown() &&
		!state.ValuesYAML.IsNull() && !state.ValuesYAML.IsUnknown() {
		equal, diags := plan.ValuesYAML.StringSemanticEquals(ctx, state.ValuesYAML)
		resp.Diagnostics.Append(diags...)
		if equal {
			plan.ValuesYAML = state.ValuesYAML
		}
	}

	plan.Edits = normalizeFleetEditPlan(ctx, plan.Edits, state.Edits, &resp.Diagnostics)
	sameConfig := plan.Org.Equal(state.Org) && plan.Cluster.Equal(state.Cluster) &&
		sameFleetValuesView(plan.View, state.View) && plan.ValuesYAML.Equal(state.ValuesYAML) && plan.Edits.Equal(state.Edits)
	ownershipChanged := false
	localOnlyEdits := false
	if len(plan.Edits.Elements()) != 0 {
		editsVal, err := plan.Edits.ToTerraformValue(ctx)
		if err == nil && editsVal.IsFullyKnown() {
			raw, diags := req.Private.GetKey(ctx, fleetManagedEditsKey)
			resp.Diagnostics.Append(diags...)
			planned := fleetEditsFromConfig(ctx, plan.Edits, &resp.Diagnostics)
			if sameConfig {
				ownershipChanged = !bytes.Equal(raw, encodeFleetManagedEdits(planned))
			} else if plan.Org.Equal(state.Org) && plan.Cluster.Equal(state.Cluster) && state.ValuesRenderState.ValueString() != "FAILURE" {
				managed := decodeFleetManagedEdits(raw, &resp.Diagnostics)
				prior := fleetEditsFromState(ctx, state.Edits, &resp.Diagnostics)
				localOnlyEdits = !resp.Diagnostics.HasError() &&
					len(planFleetEditBatch(planned, prior, managed, state.ValuesRenderState.ValueString())) == 0
			}
		}
	}
	switch {
	case state.ValuesRenderState.ValueString() == "FAILURE" || ownershipChanged:
		plan.deploymentValuesRevisionMetadata = unknownDeploymentValuesRevision()
	case sameConfig || localOnlyEdits:
		plan.deploymentValuesRevisionMetadata = state.deploymentValuesRevisionMetadata
	}
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *deploymentValuesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan deploymentValuesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Org.IsNull() || plan.Org.IsUnknown() {
		plan.Org = types.StringValue(r.provider.org)
	}
	resp.Diagnostics.Append(r.provider.checkOrgAllowed(plan.Org.ValueString())...)
	update := plan.valuesUpdate(ctx, true, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	clusterID := fleetClusterID(plan.Org.ValueString(), plan.Cluster.ValueString())
	current, err := r.fleet.GetDeploymentValues(ctx, &fleet.GetDeploymentValuesRequest{
		ClusterId: clusterID,
		View:      protoFleetValuesView(plan.View),
	})
	if err != nil {
		resp.Diagnostics.Append(fleetDeploymentValuesError("read", clusterID, err))
		return
	}
	prior := current.GetRevision()
	if !checkFleetRevision(prior, &resp.Diagnostics) {
		return
	}

	revision := r.writeValues(ctx, clusterID, update, prior.GetRevision(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if fleetRenderFailed(revision) {
		// A failed create with state would be tainted by Terraform.
		resp.Diagnostics.Append(fleetRenderFailureDiagnostic(clusterID, revision))
		return
	}
	if edits := update.GetEdits(); edits != nil {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetManagedEditsKey, encodeFleetManagedEdits(edits.GetEdits()))...)
	} else {
		if paths := changedOrDroppedFleetEditPaths(prior.GetUserEdits(), revision.GetUserEdits()); len(paths) != 0 {
			resp.Diagnostics.AddWarning("Existing Fleet edits changed", "Saving the document changed or dropped retained edits at "+strings.Join(paths, ", ")+".")
		}
		warnFleetValuesDivergence(plan, revision, &resp.Diagnostics)
	}
	plan.ID = types.StringValue(fleetDeploymentID(clusterID))
	plan.setRevision(ctx, revision, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *deploymentValuesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state deploymentValuesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.provider.checkOrgAllowed(state.Org.ValueString())...)
	if resp.Diagnostics.HasError() {
		return
	}

	clusterID := fleetClusterID(state.Org.ValueString(), state.Cluster.ValueString())
	response, err := r.fleet.GetDeploymentValues(ctx, &fleet.GetDeploymentValuesRequest{
		ClusterId: clusterID,
		View:      protoFleetValuesView(state.View),
	})
	if status.Code(err) == codes.NotFound {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.Append(fleetDeploymentValuesError("read", clusterID, err))
		return
	}
	revision := response.GetRevision()
	if !checkFleetRevision(revision, &resp.Diagnostics) {
		return
	}

	importMode, diags := req.Private.GetKey(ctx, fleetImportModeKey)
	resp.Diagnostics.Append(diags...)
	rawManaged, diags := req.Private.GetKey(ctx, fleetManagedEditsKey)
	resp.Diagnostics.Append(diags...)
	managed := decodeFleetManagedEdits(rawManaged, &resp.Diagnostics)
	if string(importMode) == `"edits"` {
		retained := slices.Clone(revision.GetUserEdits())
		slices.SortFunc(retained, func(left, right *fleet.ValuesEdit) int { return slices.Compare(left.GetPath(), right.GetPath()) })
		managed = fleetManagedEdits(retained)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetManagedEditsKey, encodeFleetManagedEdits(retained))...)
	}
	state.ValuesYAML = fleetYAMLDocumentValue{StringValue: types.StringNull()}
	if managed != nil {
		state.Edits = reconcileFleetEditState(ctx, managed, revision.GetUserEdits(), &resp.Diagnostics)
	} else {
		state.Edits = types.ListValueMust(fleetEditObjectType, nil)
		if raw := revision.GetValuesYaml(); raw != "" {
			state.ValuesYAML = fleetYAMLDocumentValue{StringValue: types.StringValue(raw)}
		}
	}
	if len(importMode) != 0 {
		if fleetRenderFailed(revision) {
			failure := fleetRenderFailureDiagnostic(clusterID, revision)
			resp.Diagnostics.AddWarning("Imported deployment with failed Fleet values render", failure.Detail())
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetImportModeKey, nil)...)
	}
	state.setRevision(ctx, revision, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}
}

func (r *deploymentValuesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state, plan deploymentValuesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.provider.checkOrgAllowed(plan.Org.ValueString())...)
	update := plan.valuesUpdate(ctx, true, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if state.Revision.ValueInt64() <= 0 {
		resp.Diagnostics.AddError("Deployment revision missing from state", "Refresh the resource and re-plan before applying deployment values.")
		return
	}
	if state.ValuesRenderState.ValueString() != "FAILURE" &&
		plan.Org.Equal(state.Org) && plan.Cluster.Equal(state.Cluster) &&
		!plan.View.Equal(state.View) && sameFleetValuesView(plan.View, state.View) &&
		!plan.ValuesYAML.IsNull() && !state.ValuesYAML.IsNull() &&
		equalFleetYAMLDocuments(plan.ValuesYAML.ValueString(), state.ValuesYAML.ValueString()) {
		plan.deploymentValuesRevisionMetadata = state.deploymentValuesRevisionMetadata
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}

	rawManaged, diags := req.Private.GetKey(ctx, fleetManagedEditsKey)
	resp.Diagnostics.Append(diags...)
	var nextManaged []byte
	if edits := update.GetEdits(); edits != nil {
		managed := decodeFleetManagedEdits(rawManaged, &resp.Diagnostics)
		planned := edits.GetEdits()
		nextManaged = encodeFleetManagedEdits(planned)
		prior := fleetEditsFromState(ctx, state.Edits, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		wire := planFleetEditBatch(planned, prior, managed, state.ValuesRenderState.ValueString())
		if len(wire) == 0 {
			plan.deploymentValuesRevisionMetadata = state.deploymentValuesRevisionMetadata
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetManagedEditsKey, nextManaged)...)
			return
		}
		edits.Edits = wire
	}
	if resp.Diagnostics.HasError() {
		return
	}
	clusterID := fleetClusterID(plan.Org.ValueString(), plan.Cluster.ValueString())
	revision := r.writeValues(ctx, clusterID, update, uint64(state.Revision.ValueInt64()), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.setRevision(ctx, revision, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if nextManaged != nil || rawManaged != nil {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetManagedEditsKey, nextManaged)...)
	}
	if fleetRenderFailed(revision) {
		resp.Diagnostics.Append(fleetRenderFailureDiagnostic(clusterID, revision))
		return
	}
	if update.GetDocument() != nil {
		warnFleetValuesDivergence(plan, revision, &resp.Diagnostics)
	}
}

func (r *deploymentValuesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state deploymentValuesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.provider.checkOrgAllowed(state.Org.ValueString())...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.AddWarning("Fleet values detached from Terraform state",
		fmt.Sprintf("Terraform has stopped managing deployment values for %s. The values and retained edits remain on the Fleet deployment.", state.ID.ValueString()))
}

func (r *deploymentValuesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	identifier, edits := strings.CutSuffix(req.ID, ":edits")
	org, cluster := r.provider.org, identifier
	if left, right, found := strings.Cut(identifier, "/"); found {
		org, cluster = left, right
	}
	if org == "" || cluster == "" || strings.Contains(identifier, ":") || strings.Contains(cluster, "/") {
		resp.Diagnostics.AddError("Invalid deployment values import ID", "Use cluster or org/cluster to import deployment values. Append :edits to import retained edits.")
		return
	}
	resp.Diagnostics.Append(r.provider.checkOrgAllowed(org)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), org+"/"+cluster)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("org"), org)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("cluster"), cluster)...)
	mode := `"document"`
	if edits {
		mode = `"edits"`
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, fleetImportModeKey, []byte(mode))...)
}

func (r *deploymentValuesResource) writeValues(ctx context.Context, clusterID *common.ClusterIdentifier, update *fleet.UpdateDeploymentValuesRequest, expectedRevision uint64, diags *diag.Diagnostics) *fleet.DeploymentRevision {
	update.ClusterId, update.ExpectedRevision = clusterID, expectedRevision
	response, err := r.fleet.UpdateDeploymentValues(ctx, update)
	if err != nil {
		diags.Append(fleetDeploymentValuesError("save", clusterID, err))
		return nil
	}
	revision := response.GetRevision()
	if !checkFleetRevision(revision, diags) {
		return nil
	}
	return revision
}
