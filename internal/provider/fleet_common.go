package provider

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"
)

const (
	fleetValuesView     = "FLEET_VALUES"
	fleetFullValuesView = "FULL_VALUES"
	fleetClustersDocs   = "https://www.union.ai/docs/v2/union/user-guide/cluster-workload-management/clusters/#clusters"
)

func fleetClusterID(org, cluster string) *common.ClusterIdentifier {
	return &common.ClusterIdentifier{Organization: org, Name: cluster}
}

func fleetDeploymentID(cluster *common.ClusterIdentifier) string {
	return cluster.GetOrganization() + "/" + cluster.GetName()
}

func protoFleetValuesView(view types.String) fleet.ValuesView {
	if view.ValueString() == fleetFullValuesView {
		return fleet.ValuesView_VALUES_VIEW_FULL_VALUES
	}
	return fleet.ValuesView_VALUES_VIEW_FLEET_VALUES
}

func sameFleetValuesView(left, right types.String) bool {
	if left.IsUnknown() || right.IsUnknown() {
		return false
	}
	return protoFleetValuesView(left) == protoFleetValuesView(right)
}

type deploymentValuesRevisionMetadata struct {
	Revision               types.Int64  `tfsdk:"revision"`
	RevisionState          types.String `tfsdk:"revision_state"`
	RevisionCause          types.String `tfsdk:"revision_cause"`
	ValuesFingerprint      types.String `tfsdk:"values_fingerprint"`
	IntentFingerprint      types.String `tfsdk:"intent_fingerprint"`
	ValuesRenderState      types.String `tfsdk:"values_render_state"`
	ValuesRenderReasonCode types.String `tfsdk:"values_render_reason_code"`
	ValuesRenderMessage    types.String `tfsdk:"values_render_message"`
	LifecycleMessage       types.String `tfsdk:"lifecycle_message"`
	ChartName              types.String `tfsdk:"chart_name"`
	ChartVersion           types.String `tfsdk:"chart_version"`
	UserEditPaths          types.List   `tfsdk:"user_edit_paths"`
}

func unknownDeploymentValuesRevision() deploymentValuesRevisionMetadata {
	return deploymentValuesRevisionMetadata{
		Revision:               types.Int64Unknown(),
		RevisionState:          types.StringUnknown(),
		RevisionCause:          types.StringUnknown(),
		ValuesFingerprint:      types.StringUnknown(),
		IntentFingerprint:      types.StringUnknown(),
		ValuesRenderState:      types.StringUnknown(),
		ValuesRenderReasonCode: types.StringUnknown(),
		ValuesRenderMessage:    types.StringUnknown(),
		LifecycleMessage:       types.StringUnknown(),
		ChartName:              types.StringUnknown(),
		ChartVersion:           types.StringUnknown(),
		UserEditPaths:          types.ListUnknown(types.StringType),
	}
}

func (m *deploymentValuesRevisionMetadata) setRevision(ctx context.Context, revision *fleet.DeploymentRevision, diags *diag.Diagnostics) {
	render := revision.GetValuesRender()
	paths, listDiags := types.ListValueFrom(ctx, types.StringType, fleetUserEditPaths(revision))
	diags.Append(listDiags...)
	*m = deploymentValuesRevisionMetadata{
		Revision:               types.Int64Value(int64(revision.GetRevision())),
		RevisionState:          fleetEnumValue(revision.GetState().String(), "DEPLOYMENT_REVISION_STATE_"),
		RevisionCause:          fleetEnumValue(revision.GetCause().String(), "DEPLOYMENT_REVISION_CAUSE_"),
		ValuesFingerprint:      types.StringValue(revision.GetValuesFingerprint()),
		IntentFingerprint:      types.StringValue(revision.GetIntentFingerprint()),
		ValuesRenderState:      fleetEnumValue(render.GetState().String(), "VALUES_RENDER_STATE_"),
		ValuesRenderReasonCode: types.StringValue(render.GetReasonCode()),
		ValuesRenderMessage:    types.StringValue(render.GetMessage()),
		LifecycleMessage:       types.StringValue(revision.GetLifecycleMessage()),
		ChartName:              types.StringValue(revision.GetChart().GetChartName()),
		ChartVersion:           types.StringValue(revision.GetChart().GetVersion()),
		UserEditPaths:          paths,
	}
}

func fleetEnumValue(value, prefix string) types.String {
	name := strings.TrimPrefix(value, prefix)
	if name == "UNSPECIFIED" {
		name = ""
	}
	return types.StringValue(name)
}

func fleetUserEditPaths(revision *fleet.DeploymentRevision) []string {
	paths := make([]string, 0, len(revision.GetUserEdits()))
	for _, edit := range revision.GetUserEdits() {
		paths = append(paths, strings.Join(edit.GetPath(), "."))
	}
	return paths
}

func formatFleetEditPath(path []string) string {
	segments := make([]string, len(path))
	for i, segment := range path {
		segments[i] = strconv.Quote(segment)
	}
	return "[" + strings.Join(segments, ".") + "]"
}

func changedOrDroppedFleetEditPaths(prior, updated []*fleet.ValuesEdit) []string {
	updatedByPath := make(map[string]*fleet.ValuesEdit, len(updated))
	for _, edit := range updated {
		updatedByPath[formatFleetEditPath(edit.GetPath())] = edit
	}
	var changed []string
	for _, edit := range prior {
		path := formatFleetEditPath(edit.GetPath())
		current := updatedByPath[path]
		if current == nil || edit.GetOp() != current.GetOp() || !equalFleetEditValues(edit.GetValueYaml(), current.GetValueYaml()) {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

func equalFleetEditValues(left, right string) bool {
	if left == right {
		return true
	}
	canonical := func(raw string) (fleetYAMLDocument, error) {
		var value yaml.Node
		if err := yaml.Unmarshal([]byte(raw), &value); err != nil {
			return fleetYAMLDocument{}, err
		}
		if len(value.Content) != 1 {
			return fleetYAMLDocument{}, nodeError("edit value must have one YAML root", &value)
		}
		node, err := canonicalNode(value.Content[0])
		if err != nil {
			return fleetYAMLDocument{}, err
		}
		return encodeDocument(node)
	}
	a, errA := canonical(left)
	b, errB := canonical(right)
	return errA == nil && errB == nil && bytes.Equal(a.YAML, b.YAML)
}

func checkFleetRevision(revision *fleet.DeploymentRevision, diags *diag.Diagnostics) bool {
	switch number := revision.GetRevision(); {
	case number == 0:
		diags.AddError("Deployment values are not initialized", "Fleet did not return an initialized deployment revision.")
	case number > math.MaxInt64:
		diags.AddError("Fleet revision out of range", fmt.Sprintf("Fleet returned revision %d, which exceeds the Terraform revision attribute's range.", number))
	default:
		return true
	}
	return false
}

func fleetRenderFailed(revision *fleet.DeploymentRevision) bool {
	return revision.GetValuesRender().GetState() == fleet.ValuesRenderState_VALUES_RENDER_STATE_FAILURE
}

func fleetRenderFailureDiagnostic(cluster *common.ClusterIdentifier, revision *fleet.DeploymentRevision) diag.Diagnostic {
	render := revision.GetValuesRender()
	return diag.NewErrorDiagnostic("Fleet deployment values render failed", fmt.Sprintf(
		"Fleet saved revision %d for %s with render failure %q. %s",
		revision.GetRevision(), fleetDeploymentID(cluster), render.GetReasonCode(), render.GetMessage(),
	))
}

func warnFleetValuesDivergence(plan deploymentValuesModel, revision *fleet.DeploymentRevision, diags *diag.Diagnostics) {
	rendered := revision.GetValuesYaml()
	if protoFleetValuesView(plan.View) == fleet.ValuesView_VALUES_VIEW_FLEET_VALUES &&
		rendered != "" && !equalFleetYAMLDocuments(rendered, plan.ValuesYAML.ValueString()) {
		diags.AddWarning("Fleet rendered values differ from the submitted document",
			"Fleet saved the revision, and its rendered values differ from values_yaml. Review the drift in the next Terraform plan.")
	}
}

func fleetDeploymentValuesError(action string, cluster *common.ClusterIdentifier, err error) diag.Diagnostic {
	rpc := status.Convert(err)
	deployment := fleetDeploymentID(cluster)
	switch rpc.Code() {
	case codes.NotFound:
		return diag.NewErrorDiagnostic("Fleet-managed deployment not found", fmt.Sprintf(
			"Fleet has no deployment target for %s. See %s for Union self-serve clusters.", deployment, fleetClustersDocs,
		))
	case codes.FailedPrecondition:
		switch {
		case strings.Contains(rpc.Message(), "moved on"):
			return diag.NewErrorDiagnostic("Fleet deployment revision conflict", rpc.Message()+". Refresh state, run terraform plan, and apply the new plan.")
		case strings.Contains(rpc.Message(), "not initialized"):
			return diag.NewErrorDiagnostic("Deployment values are not initialized", fmt.Sprintf("Wait for Fleet to initialize deployment values for %s, then re-plan.", deployment))
		case strings.Contains(rpc.Message(), "no rendered values to compare"):
			return diag.NewErrorDiagnostic("Fleet revision has no rendered values", rpc.Message()+". Use explicit Fleet values edits to recover the deployment, then refresh and re-plan.")
		default:
			if rpc.Message() != "" {
				return diag.NewErrorDiagnostic("Fleet deployment values precondition failed",
					fmt.Sprintf("Could not %s deployment values for %s: %s", action, deployment, rpc.Message()))
			}
		}
	case codes.Unavailable:
		if rpc.Message() != "" {
			return diag.NewErrorDiagnostic("Fleet deployment values service unavailable",
				fmt.Sprintf("Could not %s deployment values for %s: %s", action, deployment, rpc.Message()))
		}
	case codes.PermissionDenied:
		return diag.NewErrorDiagnostic("Fleet deployment values access denied",
			"Check ACTION_MANAGE_CLUSTER access and the custom_cloud_configuration entitlement. "+rpc.Message())
	case codes.InvalidArgument:
		return diag.NewErrorDiagnostic("Fleet rejected deployment values", rpc.Message())
	case codes.Unimplemented:
		return diag.NewErrorDiagnostic("Stored templates are required for deployment values",
			"The Fleet control plane must support stored deployment templates for this values operation.")
	}
	return diag.NewErrorDiagnostic("Fleet deployment values request failed",
		fmt.Sprintf("Could not %s deployment values for %s. Fleet returned %s.", action, deployment, rpc.Code()))
}
