package provider

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"gopkg.in/yaml.v3"
)

const fleetManagedEditsKey = "managed_edits"

type deploymentValuesEdit struct {
	Op        types.String       `tfsdk:"op"`
	Path      types.List         `tfsdk:"path"`
	ValueYAML fleetEditValueYAML `tfsdk:"value_yaml"`
}

var fleetEditObjectType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"op":         types.StringType,
	"path":       types.ListType{ElemType: types.StringType},
	"value_yaml": fleetEditValueYAMLType{},
}}

func deploymentValuesEditBlock() schema.ListNestedBlock {
	return schema.ListNestedBlock{
		MarkdownDescription: "Manages specific Fleet values paths. Mutually exclusive with values_yaml.",
		NestedObject: schema.NestedBlockObject{
			Attributes: map[string]schema.Attribute{
				"op": schema.StringAttribute{
					Required: true,
					MarkdownDescription: "SET, REMOVE, or RESET. SET and REMOVE replace retained edits on the path and its descendants. " +
						"RESET clears the retained edit on the exact path.",
				},
				"path": schema.ListAttribute{
					Required:            true,
					ElementType:         types.StringType,
					MarkdownDescription: "Nonempty list of literal mapping keys. Dots within a key are preserved.",
				},
				"value_yaml": schema.StringAttribute{
					Optional:            true,
					Sensitive:           true,
					CustomType:          fleetEditValueYAMLType{},
					MarkdownDescription: "One YAML value for SET. Use the string `null` to set a YAML null.",
				},
			},
		},
	}
}

func fleetEditOp(op string) fleet.ValuesEditOp {
	switch op {
	case "SET":
		return fleet.ValuesEditOp_VALUES_EDIT_OP_SET
	case "REMOVE":
		return fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE
	case "RESET":
		return fleet.ValuesEditOp_VALUES_EDIT_OP_RESET
	default:
		return fleet.ValuesEditOp_VALUES_EDIT_OP_UNSPECIFIED
	}
}

func fleetEditsFromConfig(ctx context.Context, list types.List, diags *diag.Diagnostics) []*fleet.ValuesEdit {
	elements := list.Elements()
	edits := make([]*fleet.ValuesEdit, 0, len(elements))
	seen := make(map[string]struct{}, len(elements))
	for index, element := range elements {
		if element.IsUnknown() {
			continue
		}
		block := path.Root("edit").AtListIndex(index)
		var edit deploymentValuesEdit
		blockDiags := element.(types.Object).As(ctx, &edit, basetypes.ObjectAsOptions{})
		diags.Append(blockDiags...)
		if blockDiags.HasError() {
			continue
		}

		wire := &fleet.ValuesEdit{}
		if !edit.Op.IsUnknown() {
			wire.Op = fleetEditOp(edit.Op.ValueString())
			if wire.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_UNSPECIFIED {
				diags.AddAttributeError(block.AtName("op"), "Invalid Fleet edit operation", "Use SET, REMOVE, or RESET.")
			}
		}
		if !edit.Path.IsUnknown() {
			var segments []types.String
			diags.Append(edit.Path.ElementsAs(ctx, &segments, false)...)
			unknown := slices.ContainsFunc(segments, types.String.IsUnknown)
			switch {
			case len(segments) == 0 || slices.ContainsFunc(segments, func(segment types.String) bool {
				return !segment.IsUnknown() && segment.ValueString() == ""
			}):
				diags.AddAttributeError(block.AtName("path"), "Invalid Fleet edit path", "Provide a nonempty list of nonempty strings.")
			case !unknown:
				wire.Path = make([]string, len(segments))
				for index, segment := range segments {
					wire.Path[index] = segment.ValueString()
				}
				key := formatFleetEditPath(wire.Path)
				if _, duplicate := seen[key]; duplicate {
					diags.AddAttributeError(block.AtName("path"), "Duplicate Fleet edit path", "The path "+key+" appears more than once.")
				}
				seen[key] = struct{}{}
			}
		}
		if !edit.ValueYAML.IsUnknown() {
			switch wire.Op {
			case fleet.ValuesEditOp_VALUES_EDIT_OP_SET:
				value, err := canonicalFleetEditYAML(edit.ValueYAML.ValueString())
				if err != nil {
					diags.AddAttributeError(block.AtName("value_yaml"), "Invalid Fleet SET value", err.Error())
				}
				wire.ValueYaml = value
			case fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE, fleet.ValuesEditOp_VALUES_EDIT_OP_RESET:
				if !edit.ValueYAML.IsNull() {
					diags.AddAttributeError(block.AtName("value_yaml"), "Unexpected Fleet edit value", "REMOVE and RESET do not accept value_yaml.")
				}
			}
		}
		edits = append(edits, wire)
	}
	return edits
}

type fleetManagedEdit struct {
	Path []string           `json:"path"`
	Op   fleet.ValuesEditOp `json:"op"`
}

func fleetManagedEdits(edits []*fleet.ValuesEdit) []fleetManagedEdit {
	managed := make([]fleetManagedEdit, len(edits))
	for index, edit := range edits {
		managed[index] = fleetManagedEdit{Path: edit.GetPath(), Op: edit.GetOp()}
	}
	return managed
}

func encodeFleetManagedEdits(edits []*fleet.ValuesEdit) []byte {
	encoded, _ := json.Marshal(fleetManagedEdits(edits)) // Only paths and operations are stored.
	return encoded
}

func decodeFleetManagedEdits(raw []byte, diags *diag.Diagnostics) []fleetManagedEdit {
	if len(raw) == 0 {
		return nil
	}
	var managed []fleetManagedEdit
	if err := json.Unmarshal(raw, &managed); err != nil || managed == nil {
		diags.AddError("Invalid Fleet edit ownership state", "Terraform could not read the managed edit paths and operations.")
	}
	return managed
}

func fleetEditsFromState(ctx context.Context, list types.List, diags *diag.Diagnostics) []*fleet.ValuesEdit {
	elements := list.Elements()
	edits := make([]*fleet.ValuesEdit, 0, len(elements))
	for _, element := range elements {
		if element.IsNull() || element.IsUnknown() {
			continue
		}
		var edit deploymentValuesEdit
		blockDiags := element.(types.Object).As(ctx, &edit, basetypes.ObjectAsOptions{})
		diags.Append(blockDiags...)
		if blockDiags.HasError() {
			continue
		}
		var segments []string
		diags.Append(edit.Path.ElementsAs(ctx, &segments, false)...)
		wire := &fleet.ValuesEdit{
			Op:   fleetEditOp(edit.Op.ValueString()),
			Path: segments,
		}
		if wire.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_SET && !edit.ValueYAML.IsNull() && !edit.ValueYAML.IsUnknown() {
			wire.ValueYaml = edit.ValueYAML.ValueString()
		}
		edits = append(edits, wire)
	}
	return edits
}

func changedFleetEdits(planned, prior []*fleet.ValuesEdit) []*fleet.ValuesEdit {
	priorByPath := make(map[string]*fleet.ValuesEdit, len(prior))
	for _, edit := range prior {
		priorByPath[formatFleetEditPath(edit.GetPath())] = edit
	}
	changed := make([]*fleet.ValuesEdit, 0, len(planned))
	for _, edit := range planned {
		prev := priorByPath[formatFleetEditPath(edit.GetPath())]
		if prev == nil || prev.GetOp() != edit.GetOp() ||
			(edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_SET && !equalFleetEditValues(prev.GetValueYaml(), edit.GetValueYaml())) {
			changed = append(changed, edit)
		}
	}
	return changed
}

func appendFleetEditResets(wireEdits, plannedEdits []*fleet.ValuesEdit, managed []fleetManagedEdit) []*fleet.ValuesEdit {
	plannedPaths := make(map[string]struct{}, len(plannedEdits))
	for _, edit := range plannedEdits {
		plannedPaths[formatFleetEditPath(edit.GetPath())] = struct{}{}
	}
	for _, prior := range managed {
		_, planned := plannedPaths[formatFleetEditPath(prior.Path)]
		if !planned && (prior.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_SET || prior.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE) {
			wireEdits = append(wireEdits, &fleet.ValuesEdit{Path: prior.Path, Op: fleet.ValuesEditOp_VALUES_EDIT_OP_RESET})
		}
	}
	return wireEdits
}

func planFleetEditBatch(planned, prior []*fleet.ValuesEdit, managed []fleetManagedEdit, renderState string) []*fleet.ValuesEdit {
	wire := appendFleetEditResets(changedFleetEdits(planned, prior), planned, managed)
	if len(wire) == 0 && renderState == "FAILURE" {
		return planned
	}
	return wire
}

func descendantFleetEdits(prefix []string, retained []*fleet.ValuesEdit) []*fleet.ValuesEdit {
	var descendants []*fleet.ValuesEdit
	for _, edit := range retained {
		editPath := edit.GetPath()
		if len(editPath) > len(prefix) && slices.Equal(editPath[:len(prefix)], prefix) {
			descendants = append(descendants, edit)
		}
	}
	slices.SortFunc(descendants, func(left, right *fleet.ValuesEdit) int {
		return slices.Compare(left.GetPath(), right.GetPath())
	})
	return descendants
}

func composeFleetEditMappingValue(baseYAML string, prefix []string, descendants []*fleet.ValuesEdit) (string, bool) {
	root, err := parseFleetEditYAML(baseYAML)
	if err != nil || root.Kind != yaml.MappingNode {
		return "", false
	}
	for _, edit := range descendants {
		if err := applyFleetEditToMapping(root, edit.GetPath()[len(prefix):], edit); err != nil {
			return "", false
		}
	}
	return string(fleetEditNodeJSON(root)), true
}

func applyFleetEditToMapping(mapping *yaml.Node, relPath []string, edit *fleet.ValuesEdit) error {
	index, exists := fleetMappingIndex(mapping, relPath[0])
	remove := edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE
	if len(relPath) == 1 {
		switch {
		case remove && exists:
			mapping.Content = slices.Delete(mapping.Content, index, index+2)
		case !remove:
			value, err := parseFleetEditYAML(edit.GetValueYaml())
			if err != nil {
				return err
			}
			if exists {
				mapping.Content[index+1] = value
			} else {
				mapping.Content = slices.Insert(mapping.Content, index, canonicalStringNode(relPath[0]), value)
			}
		}
		return nil
	}
	if !exists {
		if remove {
			return nil
		}
		child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		mapping.Content = slices.Insert(mapping.Content, index, canonicalStringNode(relPath[0]), child)
	}
	child := mapping.Content[index+1]
	if child.Kind == yaml.MappingNode {
		return applyFleetEditToMapping(child, relPath[1:], edit)
	}
	if remove {
		return nil
	}
	return errors.New("cannot compose descendant edit through a non-mapping value")
}

func fleetMappingIndex(mapping *yaml.Node, key string) (int, bool) {
	for i := 0; i < len(mapping.Content); i += 2 {
		if current := mapping.Content[i].Value; current >= key {
			return i, current == key
		}
	}
	return len(mapping.Content), false
}

func reconcileFleetEditState(ctx context.Context, managed []fleetManagedEdit, retained []*fleet.ValuesEdit, diags *diag.Diagnostics) types.List {
	byPath := make(map[string]*fleet.ValuesEdit, len(retained))
	for _, edit := range retained {
		byPath[formatFleetEditPath(edit.GetPath())] = edit
	}
	visible := make([]attr.Value, 0, len(managed))
	for _, prior := range managed {
		edit := byPath[formatFleetEditPath(prior.Path)]
		descendants := descendantFleetEdits(prior.Path, retained)
		switch {
		case edit == nil:
			if prior.Op != fleet.ValuesEditOp_VALUES_EDIT_OP_RESET {
				continue
			}
			edit = &fleet.ValuesEdit{Path: prior.Path, Op: prior.Op}
		case prior.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE && len(descendants) != 0:
			continue
		case prior.Op == fleet.ValuesEditOp_VALUES_EDIT_OP_SET && len(descendants) != 0:
			if edit.GetOp() != fleet.ValuesEditOp_VALUES_EDIT_OP_SET {
				continue
			}
			composed, ok := composeFleetEditMappingValue(edit.GetValueYaml(), prior.Path, descendants)
			if !ok {
				continue
			}
			edit = &fleet.ValuesEdit{Path: edit.GetPath(), Op: edit.GetOp(), ValueYaml: composed}
		}
		segments, pathDiags := types.ListValueFrom(ctx, types.StringType, edit.GetPath())
		diags.Append(pathDiags...)
		value := types.StringNull()
		if edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_SET {
			value = types.StringValue(edit.GetValueYaml())
		}
		visible = append(visible, types.ObjectValueMust(fleetEditObjectType.AttrTypes, map[string]attr.Value{
			"op":         types.StringValue(strings.TrimPrefix(edit.GetOp().String(), "VALUES_EDIT_OP_")),
			"path":       segments,
			"value_yaml": fleetEditValueYAML{StringValue: value},
		}))
	}
	return types.ListValueMust(fleetEditObjectType, visible)
}

func normalizeFleetEditPlan(ctx context.Context, plan, state types.List, diags *diag.Diagnostics) types.List {
	planned, prior := plan.Elements(), state.Elements()
	for index := 0; index < min(len(planned), len(prior)); index++ {
		if planned[index].IsUnknown() || prior[index].IsUnknown() {
			continue
		}
		plannedBlock, priorBlock := planned[index].(types.Object), prior[index].(types.Object)
		attrs, priorAttrs := plannedBlock.Attributes(), priorBlock.Attributes()
		if attrs["op"].Equal(priorAttrs["op"]) && attrs["path"].Equal(priorAttrs["path"]) {
			equal, comparisonDiags := attrs["value_yaml"].(fleetEditValueYAML).StringSemanticEquals(ctx, priorAttrs["value_yaml"].(fleetEditValueYAML))
			diags.Append(comparisonDiags...)
			if equal {
				planned[index] = priorBlock
			}
		}
	}
	if len(planned) == 0 {
		return plan
	}
	return types.ListValueMust(fleetEditObjectType, planned)
}
