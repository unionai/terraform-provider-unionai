package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"
)

func mergeFakeFleetDocuments(base, overlay fleetYAMLDocument) (fleetYAMLDocument, error) {
	root, err := canonicalRoot(base.YAML)
	if err != nil {
		return fleetYAMLDocument{}, err
	}
	changes, err := canonicalRoot(overlay.YAML)
	if err != nil {
		return fleetYAMLDocument{}, err
	}
	mergeFakeFleetMappings(root, changes)
	return encodeDocument(root)
}

func mergeFakeFleetMappings(base, overlay *yaml.Node) {
	for i := 0; i < len(overlay.Content); i += 2 {
		key, value := overlay.Content[i], overlay.Content[i+1]
		index, exists := fakeFleetMappingIndex(base, key.Value)
		switch {
		case !exists:
			base.Content = slices.Insert(base.Content, index, key, value)
		case base.Content[index+1].Kind == yaml.MappingNode && value.Kind == yaml.MappingNode:
			mergeFakeFleetMappings(base.Content[index+1], value)
		default:
			base.Content[index+1] = value
		}
	}
}

func diffFakeFleetDocuments(base, submitted fleetYAMLDocument) ([]*fleet.ValuesEdit, error) {
	left, err := canonicalRoot(base.YAML)
	if err != nil {
		return nil, err
	}
	right, err := canonicalRoot(submitted.YAML)
	if err != nil {
		return nil, err
	}
	return diffFakeFleetMappings(nil, left, right)
}

// Fleet diffs mappings recursively. A changed scalar, list, or node kind is a SET.
func diffFakeFleetMappings(path []string, left, right *yaml.Node) ([]*fleet.ValuesEdit, error) {
	var changes []*fleet.ValuesEdit
	for i := 0; i < len(left.Content); i += 2 {
		if _, exists := fakeFleetMappingIndex(right, left.Content[i].Value); !exists {
			changes = append(changes, &fleet.ValuesEdit{
				Path: append(slices.Clone(path), left.Content[i].Value),
				Op:   fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE,
			})
		}
	}
	for i := 0; i < len(right.Content); i += 2 {
		key, value := right.Content[i].Value, right.Content[i+1]
		index, exists := fakeFleetMappingIndex(left, key)
		editPath := append(slices.Clone(path), key)
		if exists {
			prior := left.Content[index+1]
			if prior.Kind == yaml.MappingNode && value.Kind == yaml.MappingNode {
				nested, err := diffFakeFleetMappings(editPath, prior, value)
				if err != nil {
					return nil, err
				}
				changes = append(changes, nested...)
				continue
			}
			if bytes.Equal(fleetEditNodeJSON(prior), fleetEditNodeJSON(value)) {
				continue
			}
		}
		changes = append(changes, &fleet.ValuesEdit{
			Path: editPath, Op: fleet.ValuesEditOp_VALUES_EDIT_OP_SET, ValueYaml: string(fleetEditNodeJSON(value)),
		})
	}
	return changes, nil
}

func validateFakeFleetEdits(edits []*fleet.ValuesEdit) ([]*fleet.ValuesEdit, [][]string, error) {
	if len(edits) == 0 {
		return nil, nil, errors.New("edits must contain at least one edit")
	}
	seen := make(map[string]struct{}, len(edits))
	var changes []*fleet.ValuesEdit
	var resets [][]string
	for _, edit := range edits {
		path := edit.GetPath()
		if len(path) == 0 || slices.Contains(path, "") {
			return nil, nil, errors.New("edit paths must have non-empty segments")
		}
		key := formatFleetEditPath(path)
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, fmt.Errorf("edit at %s: the path appears more than once", key)
		}
		seen[key] = struct{}{}
		switch edit.GetOp() {
		case fleet.ValuesEditOp_VALUES_EDIT_OP_SET:
			node, err := parseFleetEditYAML(edit.GetValueYaml())
			if err != nil {
				return nil, nil, fmt.Errorf("edit at %s: %w", key, err)
			}
			changes = append(changes, &fleet.ValuesEdit{Op: edit.GetOp(), Path: path, ValueYaml: encodeFakeFleetEditValue(node)})
		case fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE, fleet.ValuesEditOp_VALUES_EDIT_OP_RESET:
			if edit.GetValueYaml() != "" {
				return nil, nil, fmt.Errorf("edit at %s: only SET carries a value", key)
			}
			if edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_RESET {
				resets = append(resets, path)
			} else {
				changes = append(changes, edit)
			}
		default:
			return nil, nil, fmt.Errorf("edit at %s: unsupported operation", key)
		}
	}
	return changes, resets, nil
}

func encodeFakeFleetEditValue(node *yaml.Node) string {
	want := fleetEditNodeJSON(node)
	encoded, err := yaml.Marshal(node)
	if err == nil {
		candidate := strings.TrimSuffix(string(encoded), "\n")
		if strings.Contains(candidate, "\n") {
			candidate = string(encoded)
		}
		if parsed, err := parseFleetEditYAML(candidate); err == nil && bytes.Equal(want, fleetEditNodeJSON(parsed)) {
			return candidate
		}
	}
	return string(want)
}

func fakeFleetChangingEdits(prior *fleet.DeploymentRevision, changes []*fleet.ValuesEdit) bool {
	if len(changes) == 0 {
		return false
	}
	if prior.GetValuesYaml() == "" {
		return true
	}
	root, err := canonicalRoot([]byte(prior.GetValuesYaml()))
	if err != nil {
		return true
	}
	for _, edit := range changes {
		if edit.GetOp() != fleet.ValuesEditOp_VALUES_EDIT_OP_SET {
			return true
		}
		current, found := fakeFleetValueAt(root, edit.GetPath())
		node, err := parseFleetEditYAML(edit.GetValueYaml())
		if !found || err != nil || !bytes.Equal(fleetEditNodeJSON(current), fleetEditNodeJSON(node)) {
			return true
		}
	}
	return false
}

func fakeFleetValueAt(mapping *yaml.Node, path []string) (*yaml.Node, bool) {
	node := mapping
	for _, segment := range path {
		if node.Kind != yaml.MappingNode {
			return nil, false
		}
		index, found := fakeFleetMappingIndex(node, segment)
		if !found {
			return nil, false
		}
		node = node.Content[index+1]
	}
	return node, len(path) > 0
}

func mergeFakeFleetEdits(prior, changes []*fleet.ValuesEdit, resets [][]string) []*fleet.ValuesEdit {
	merged := make([]*fleet.ValuesEdit, 0, len(prior)+len(changes))
	for _, edit := range prior {
		replaced := slices.ContainsFunc(changes, func(change *fleet.ValuesEdit) bool {
			path, prefix := edit.GetPath(), change.GetPath()
			return len(path) >= len(prefix) && slices.Equal(path[:len(prefix)], prefix)
		})
		reset := slices.ContainsFunc(resets, func(path []string) bool { return slices.Equal(edit.GetPath(), path) })
		if !replaced && !reset {
			merged = append(merged, edit)
		}
	}
	merged = append(merged, changes...)
	slices.SortFunc(merged, func(a, b *fleet.ValuesEdit) int { return slices.Compare(a.GetPath(), b.GetPath()) })
	return merged
}

func applyFakeFleetEdits(generated fleetYAMLDocument, edits []*fleet.ValuesEdit) (fleetYAMLDocument, error) {
	root, err := canonicalRoot(generated.YAML)
	if err != nil {
		return fleetYAMLDocument{}, err
	}
	for _, edit := range edits {
		if len(edit.GetPath()) == 0 || slices.Contains(edit.GetPath(), "") {
			return fleetYAMLDocument{}, errors.New("edit paths must have non-empty segments")
		}
		if err := applyFakeFleetEdit(root, edit.GetPath(), edit); err != nil {
			return fleetYAMLDocument{}, err
		}
	}
	if len(root.Content) == 0 {
		return fleetYAMLDocument{}, errors.New("edits leave the values document empty")
	}
	return encodeDocument(root)
}

func applyFakeFleetEdit(root *yaml.Node, path []string, edit *fleet.ValuesEdit) error {
	index, exists := fakeFleetMappingIndex(root, path[0])
	remove := edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE
	if len(path) == 1 {
		switch {
		case remove && exists:
			root.Content = slices.Delete(root.Content, index, index+2)
		case !remove:
			value, err := parseFleetEditYAML(edit.GetValueYaml())
			if err != nil {
				return err
			}
			if exists {
				root.Content[index+1] = value
			} else {
				root.Content = slices.Insert(root.Content, index, canonicalStringNode(path[0]), value)
			}
		}
		return nil
	}
	if !exists {
		if remove {
			return nil
		}
		child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = slices.Insert(root.Content, index, canonicalStringNode(path[0]), child)
	}
	child := root.Content[index+1]
	if child.Kind == yaml.MappingNode {
		return applyFakeFleetEdit(child, path[1:], edit)
	}
	if remove {
		return nil
	}
	return fmt.Errorf("cannot set %s through a non-mapping value", formatFleetEditPath(edit.GetPath()))
}

func fakeFleetMappingIndex(mapping *yaml.Node, key string) (int, bool) {
	for i := 0; i < len(mapping.Content); i += 2 {
		if current := mapping.Content[i].Value; current >= key {
			return i, current == key
		}
	}
	return len(mapping.Content), false
}

func fakeFleetIntentFingerprint(edits []*fleet.ValuesEdit) (string, error) {
	type storedEdit struct {
		Path  []string        `json:"path"`
		Op    string          `json:"op"`
		Value json.RawMessage `json:"value,omitempty"`
	}
	stored := make([]storedEdit, 0, len(edits))
	for _, edit := range edits {
		entry := storedEdit{Path: edit.GetPath(), Op: "remove"}
		if edit.GetOp() == fleet.ValuesEditOp_VALUES_EDIT_OP_SET {
			node, err := parseFleetEditYAML(edit.GetValueYaml())
			if err != nil {
				return "", err
			}
			entry.Op, entry.Value = "set", fleetEditNodeJSON(node)
		}
		stored = append(stored, entry)
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(encoded)), nil
}

func advanceFakeFleetRevision(t *fakeFleetTarget, rendered fleetYAMLDocument) {
	next := t.current()
	next.PreviousRevision = proto.Uint64(next.GetRevision())
	next.Revision++
	next.ValuesYaml = string(rendered.YAML)
	next.ValuesFingerprint = rendered.Fingerprint
	t.record(next)
}
