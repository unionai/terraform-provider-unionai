package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"gopkg.in/yaml.v3"
)

var (
	_ basetypes.StringTypable                    = fleetEditValueYAMLType{}
	_ basetypes.StringValuableWithSemanticEquals = fleetEditValueYAML{}
)

type fleetEditValueYAMLType struct {
	basetypes.StringType
}

func (t fleetEditValueYAMLType) Equal(other attr.Type) bool {
	value, ok := other.(fleetEditValueYAMLType)
	return ok && t.StringType.Equal(value.StringType)
}

func (fleetEditValueYAMLType) String() string {
	return "fleetEditValueYAMLType"
}

func (fleetEditValueYAMLType) ValueFromString(_ context.Context, value basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return fleetEditValueYAML{StringValue: value}, nil
}

func (t fleetEditValueYAMLType) ValueFromTerraform(ctx context.Context, input tftypes.Value) (attr.Value, error) {
	value, err := t.StringType.ValueFromTerraform(ctx, input)
	if err != nil {
		return nil, err
	}
	return fleetEditValueYAML{StringValue: value.(basetypes.StringValue)}, nil
}

type fleetEditValueYAML struct {
	basetypes.StringValue
}

func (v fleetEditValueYAML) String() string {
	if v.IsNull() {
		return "<null>"
	}
	if v.IsUnknown() {
		return "<unknown>"
	}
	return "<sensitive>"
}

func (fleetEditValueYAML) Type(context.Context) attr.Type {
	return fleetEditValueYAMLType{}
}

func (v fleetEditValueYAML) Equal(other attr.Value) bool {
	value, ok := other.(fleetEditValueYAML)
	return ok && v.StringValue.Equal(value.StringValue)
}

func (v fleetEditValueYAML) StringSemanticEquals(_ context.Context, other basetypes.StringValuable) (bool, diag.Diagnostics) {
	value, ok := other.(fleetEditValueYAML)
	if !ok {
		var diags diag.Diagnostics
		diags.AddError("Invalid Fleet edit value comparison", fmt.Sprintf("Expected a Fleet edit YAML value, got %T.", other))
		return false, diags
	}
	if v.IsNull() || v.IsUnknown() || value.IsNull() || value.IsUnknown() {
		return v.Equal(value), nil
	}
	return equalFleetEditValues(v.ValueString(), value.ValueString()), nil
}

func parseFleetEditYAML(raw string) (*yaml.Node, error) {
	root, err := parseSingleYAMLRoot([]byte(raw))
	if errors.Is(err, io.EOF) {
		return nil, errors.New("value is required; use null for an explicit null")
	}
	if err != nil {
		return nil, err
	}
	return canonicalNode(root)
}

func canonicalFleetEditYAML(raw string) (string, error) {
	node, err := parseFleetEditYAML(raw)
	if err != nil {
		return "", err
	}
	encoded, err := yaml.Marshal(node)
	if err != nil {
		return "", errors.New("could not encode Fleet edit value")
	}
	wire := strings.TrimSuffix(string(encoded), "\n")
	if strings.Contains(wire, "\n") {
		// A block scalar at the end of the value can include the final newline.
		wire = string(encoded)
	}
	roundTrip, err := parseFleetEditYAML(wire)
	if err != nil || !bytes.Equal(fleetEditNodeJSON(node), fleetEditNodeJSON(roundTrip)) {
		return "", errors.New("edit value contains strings that cannot be round-tripped in Fleet canonical YAML")
	}
	return wire, nil
}

func equalFleetEditValues(left, right string) bool {
	if left == right {
		return true
	}
	a, errA := parseFleetEditYAML(left)
	b, errB := parseFleetEditYAML(right)
	return errA == nil && errB == nil && bytes.Equal(fleetEditNodeJSON(a), fleetEditNodeJSON(b))
}

// The canonical nodes already have sorted mapping keys and normalized number text.
func fleetEditNodeJSON(node *yaml.Node) json.RawMessage {
	var value any
	switch node.Kind {
	case yaml.MappingNode:
		mapping := make(map[string]json.RawMessage, len(node.Content)/2)
		for index := 0; index < len(node.Content); index += 2 {
			mapping[node.Content[index].Value] = fleetEditNodeJSON(node.Content[index+1])
		}
		value = mapping
	case yaml.SequenceNode:
		elements := make([]json.RawMessage, len(node.Content))
		for index, child := range node.Content {
			elements[index] = fleetEditNodeJSON(child)
		}
		value = elements
	default:
		if node.Tag != "!!str" {
			return json.RawMessage(node.Value)
		}
		value = node.Value
	}
	encoded, _ := json.Marshal(value) // Canonical nodes contain only JSON values.
	return encoded
}
