package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"gopkg.in/yaml.v3"
)

var (
	_ basetypes.StringTypable                    = fleetYAMLDocumentType{}
	_ basetypes.StringValuableWithSemanticEquals = fleetYAMLDocumentValue{}
)

type fleetYAMLDocumentType struct {
	basetypes.StringType
}

func (t fleetYAMLDocumentType) Equal(other attr.Type) bool {
	value, ok := other.(fleetYAMLDocumentType)
	return ok && t.StringType.Equal(value.StringType)
}

func (t fleetYAMLDocumentType) String() string {
	return "fleetYAMLDocumentType"
}

func (t fleetYAMLDocumentType) ValueFromString(_ context.Context, value basetypes.StringValue) (basetypes.StringValuable, diag.Diagnostics) {
	return fleetYAMLDocumentValue{StringValue: value}, nil
}

func (t fleetYAMLDocumentType) ValueFromTerraform(ctx context.Context, input tftypes.Value) (attr.Value, error) {
	value, err := t.StringType.ValueFromTerraform(ctx, input)
	if err != nil {
		return nil, err
	}
	return fleetYAMLDocumentValue{StringValue: value.(basetypes.StringValue)}, nil
}

type fleetYAMLDocumentValue struct {
	basetypes.StringValue
}

func (v fleetYAMLDocumentValue) String() string {
	if v.IsNull() {
		return "<null>"
	}
	if v.IsUnknown() {
		return "<unknown>"
	}
	return "<sensitive>"
}

func (v fleetYAMLDocumentValue) Type(context.Context) attr.Type {
	return fleetYAMLDocumentType{}
}

func (v fleetYAMLDocumentValue) Equal(other attr.Value) bool {
	value, ok := other.(fleetYAMLDocumentValue)
	return ok && v.StringValue.Equal(value.StringValue)
}

func (v fleetYAMLDocumentValue) StringSemanticEquals(_ context.Context, other basetypes.StringValuable) (bool, diag.Diagnostics) {
	value, ok := other.(fleetYAMLDocumentValue)
	if !ok {
		var diags diag.Diagnostics
		diags.AddError("Invalid Fleet YAML comparison", fmt.Sprintf("Expected a Fleet YAML document, got %T.", other))
		return false, diags
	}
	if v.IsNull() || v.IsUnknown() || value.IsNull() || value.IsUnknown() {
		return v.Equal(value), nil
	}
	return equalFleetYAMLDocuments(v.ValueString(), value.ValueString()), nil
}

func equalFleetYAMLDocuments(left, right string) bool {
	if left == right {
		return true
	}
	a, errA := canonicalizeValuesDocument([]byte(left))
	b, errB := canonicalizeValuesDocument([]byte(right))
	return errA == nil && errB == nil && bytes.Equal(a.YAML, b.YAML)
}

var (
	yamlLinePattern          = regexp.MustCompile(`(?:^|[ :])line ([0-9]+)(?:: column ([0-9]+))?`)
	yaml11Base60FloatPattern = regexp.MustCompile(`^[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+(?:\.[0-9_]*)?$`)
)

// fleetYAMLDocument is a normalized Fleet values document and the fingerprint of its
// exact serialized bytes.
type fleetYAMLDocument struct {
	YAML        []byte
	Fingerprint string
}

// canonicalizeValuesDocument mirrors cloud/cluster/fleet/values/document.go.
// It parses one non-empty YAML mapping into Fleet's stable storage
// form. The accepted value domain is deliberately the same as JSON: mappings
// with string keys, lists, strings, booleans, finite numbers, and null.
func canonicalizeValuesDocument(raw []byte) (fleetYAMLDocument, error) {
	first, err := canonicalizeValuesDocumentOnce(raw)
	if err != nil {
		return fleetYAMLDocument{}, err
	}
	second, err := canonicalizeValuesDocumentOnce(first.YAML)
	if err != nil || !bytes.Equal(first.YAML, second.YAML) {
		return fleetYAMLDocument{}, errors.New("values document contains strings that cannot be round-tripped in Fleet canonical YAML")
	}
	return first, nil
}

func canonicalizeValuesDocumentOnce(raw []byte) (fleetYAMLDocument, error) {
	root, err := canonicalRoot(raw)
	if err != nil {
		return fleetYAMLDocument{}, err
	}
	return encodeDocument(root)
}

func canonicalRoot(raw []byte) (*yaml.Node, error) {
	root, err := parseRoot(raw)
	if err != nil {
		return nil, err
	}
	return canonicalNode(root)
}

func parseRoot(raw []byte) (*yaml.Node, error) {
	root, err := parseSingleYAMLRoot(raw)
	if errors.Is(err, io.EOF) {
		return nil, safeDecodeError(err)
	}
	if err != nil {
		return nil, err
	}
	if root.Kind != yaml.MappingNode || len(root.Content) == 0 {
		return nil, nodeError("values document root must be a non-empty mapping", root)
	}
	return root, nil
}

func parseSingleYAMLRoot(raw []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))

	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, err
		}
		return nil, safeDecodeError(err)
	}

	var trailing yaml.Node
	if err := decoder.Decode(&trailing); err == nil {
		return nil, nodeError("values must contain exactly one YAML document", &trailing)
	} else if !errors.Is(err, io.EOF) {
		return nil, safeDecodeError(err)
	}

	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return nil, nodeError("values must contain one YAML document root", &document)
	}
	return document.Content[0], nil
}

func encodeDocument(root *yaml.Node) (fleetYAMLDocument, error) {
	canonicalDocument := yaml.Node{
		Kind:    yaml.DocumentNode,
		Content: []*yaml.Node{root},
	}
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(&canonicalDocument); err != nil {
		return fleetYAMLDocument{}, fmt.Errorf("encode canonical values YAML: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return fleetYAMLDocument{}, fmt.Errorf("close canonical values YAML encoder: %w", err)
	}

	contents := output.Bytes()
	digest := sha256.Sum256(contents)
	return fleetYAMLDocument{
		YAML:        contents,
		Fingerprint: fmt.Sprintf("sha256:%x", digest),
	}, nil
}

func canonicalNode(node *yaml.Node) (*yaml.Node, error) {
	if node.Anchor != "" || node.Kind == yaml.AliasNode || node.Alias != nil {
		return nil, nodeError("YAML anchors and aliases are not supported", node)
	}

	switch node.Kind {
	case yaml.MappingNode:
		if node.Tag != "!!map" {
			return nil, nodeError("custom YAML tags are not supported", node)
		}
		return canonicalMapping(node)
	case yaml.SequenceNode:
		if node.Tag != "!!seq" {
			return nil, nodeError("custom YAML tags are not supported", node)
		}
		result := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		result.Content = make([]*yaml.Node, 0, len(node.Content))
		for _, child := range node.Content {
			canonicalChild, err := canonicalNode(child)
			if err != nil {
				return nil, err
			}
			result.Content = append(result.Content, canonicalChild)
		}
		return result, nil
	case yaml.ScalarNode:
		return canonicalScalar(node)
	default:
		return nil, nodeError("unsupported YAML node", node)
	}
}

func canonicalMapping(node *yaml.Node) (*yaml.Node, error) {
	type entry struct {
		key   *yaml.Node
		value *yaml.Node
	}

	entries := make([]entry, 0, len(node.Content)/2)
	seen := make(map[string]struct{}, len(node.Content)/2)
	for index := 0; index < len(node.Content); index += 2 {
		key := node.Content[index]
		if key.Tag == "!!merge" {
			return nil, nodeError("YAML merge keys are not supported", key)
		}
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return nil, nodeError("mapping keys must be strings", key)
		}
		if key.Anchor != "" || key.Alias != nil {
			return nil, nodeError("YAML anchors and aliases are not supported", key)
		}
		if err := validateFleetString(key.Value, key); err != nil {
			return nil, err
		}
		if _, found := seen[key.Value]; found {
			return nil, nodeError("duplicate mapping keys are not supported", key)
		}
		seen[key.Value] = struct{}{}

		value, err := canonicalNode(node.Content[index+1])
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{
			key:   canonicalStringNode(key.Value),
			value: value,
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].key.Value < entries[j].key.Value
	})
	result := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	result.Content = make([]*yaml.Node, 0, len(node.Content))
	for _, item := range entries {
		result.Content = append(result.Content, item.key, item.value)
	}
	return result, nil
}

func canonicalScalar(node *yaml.Node) (*yaml.Node, error) {
	result := &yaml.Node{Kind: yaml.ScalarNode, Tag: node.Tag}
	switch node.Tag {
	case "!!str":
		if err := validateFleetString(node.Value, node); err != nil {
			return nil, err
		}
		return canonicalStringNode(node.Value), nil
	case "!!bool":
		var value bool
		if err := node.Decode(&value); err != nil {
			return nil, nodeError("invalid boolean value", node)
		}
		result.Value = strconv.FormatBool(value)
	case "!!int":
		var value any
		if err := node.Decode(&value); err != nil {
			return nil, nodeError("invalid integer value", node)
		}
		switch typed := value.(type) {
		case int:
			result.Value = strconv.FormatInt(int64(typed), 10)
		case int64:
			result.Value = strconv.FormatInt(typed, 10)
		case uint64:
			result.Value = strconv.FormatUint(typed, 10)
		default:
			return nil, nodeError("integer is outside the supported range", node)
		}
	case "!!float":
		if node.Style&yaml.TaggedStyle == 0 && !strings.ContainsAny(node.Value, ".eE") {
			return nil, nodeError("integer is outside the supported range", node)
		}
		var value float64
		if err := node.Decode(&value); err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
			return nil, nodeError("floating-point values must be finite", node)
		}
		if value == 0 {
			result.Value = "0.0"
			break
		}
		result.Value = strconv.FormatFloat(value, 'g', -1, 64)
		if !strings.ContainsAny(result.Value, ".eE") {
			result.Value += ".0"
		}
	case "!!null":
		result.Value = "null"
	case "!!timestamp":
		return nil, nodeError("timestamp values are not supported; quote the value to preserve it as a string", node)
	case "!!binary":
		return nil, nodeError("binary values are not supported; quote the value to preserve it as a string", node)
	default:
		return nil, nodeError("custom YAML tags and non-JSON scalar types are not supported", node)
	}
	return result, nil
}

func validateFleetString(value string, node *yaml.Node) error {
	for _, r := range value {
		if r == 0x7F || (r >= 0x80 && r <= 0x9F) || r == 0xFFFE || r == 0xFFFF {
			return nodeError("unsupported control or non-character in string", node)
		}
	}
	return nil
}

func canonicalStringNode(value string) *yaml.Node {
	result := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
	if isYAML11AmbiguousString(value) {
		result.Style = yaml.DoubleQuotedStyle
	}
	return result
}

func isYAML11AmbiguousString(value string) bool {
	switch value {
	case "y", "Y", "yes", "Yes", "YES", "on", "On", "ON",
		"n", "N", "no", "No", "NO", "off", "Off", "OFF":
		return true
	default:
		return yaml11Base60FloatPattern.MatchString(value)
	}
}

func safeDecodeError(err error) error {
	match := yamlLinePattern.FindStringSubmatch(err.Error())
	if len(match) == 0 {
		return errors.New("invalid YAML")
	}
	line, _ := strconv.Atoi(match[1])
	column := 0
	if len(match) > 2 && match[2] != "" {
		column, _ = strconv.Atoi(match[2])
	}
	return positionError("invalid YAML", line, column)
}

func nodeError(rule string, node *yaml.Node) error {
	if node == nil {
		return errors.New(rule)
	}
	return positionError(rule, node.Line, node.Column)
}

func positionError(rule string, line, column int) error {
	switch {
	case line > 0 && column > 0:
		return fmt.Errorf("%s at line %d, column %d", rule, line, column)
	case line > 0:
		return fmt.Errorf("%s at line %d", rule, line)
	default:
		return errors.New(rule)
	}
}
