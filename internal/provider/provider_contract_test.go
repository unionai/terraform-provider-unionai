package provider

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// These tests check the contract the provider presents to Terraform and to the Registry, as
// Terraform itself sees it: they ask the provider server for its schema over the plugin protocol
// instead of calling each resource's Schema method. They need no Terraform CLI and no network.

// expectedResources and expectedDataSources pin the public surface of the provider. Removing or
// renaming an entry breaks every configuration that uses it, so such a change has to be made
// here on purpose.
var expectedResources = []string{
	"unionai_api_key",
	"unionai_application",
	"unionai_application_access",
	"unionai_deployment_values",
	"unionai_node_groups",
	"unionai_policy",
	"unionai_project",
	"unionai_project_domain_attributes",
	"unionai_queue",
	"unionai_role",
	"unionai_settings_override",
	"unionai_task_environment",
	"unionai_user",
	"unionai_user_access",
}

var expectedDataSources = []string{
	"unionai_api_key",
	"unionai_application",
	"unionai_application_access",
	"unionai_controlplane",
	"unionai_dataplane",
	"unionai_dataplanes",
	"unionai_node_groups",
	"unionai_policy",
	"unionai_project",
	"unionai_queue",
	"unionai_role",
	"unionai_user",
	"unionai_user_access",
}

// undocumentedResources tracks resources that predate the Registry documentation check.
var undocumentedResources = []string{
	"unionai_task_environment",
}

// deferredDocsAndExamples is removed when ENG26-2184 adds the Registry page and runnable example.
const deferredDocsAndExamples = "unionai_deployment_values"

// secretAttributeName matches attribute names that hold a credential. Terraform prints any
// attribute not marked Sensitive in plan output and logs.
var secretAttributeName = regexp.MustCompile(`(^|_)(secret|password|token|api_key|private_key)$`)

func providerSchema(t *testing.T) *tfprotov6.GetProviderSchemaResponse {
	t.Helper()
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatalf("start provider server: %v", err)
	}
	resp, err := server.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatalf("GetProviderSchema: %v", err)
	}
	return resp
}

// TestProviderContract_SchemaIsValid fails on anything the framework rejects when Terraform
// loads the provider: an invalid attribute name, a default on a non-computed attribute, two
// resources registered under one name, and so on.
func TestProviderContract_SchemaIsValid(t *testing.T) {
	resp := providerSchema(t)
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			t.Errorf("%s: %s", d.Summary, d.Detail)
		}
	}
	if resp.Provider == nil || resp.Provider.Block == nil {
		t.Fatal("provider has no schema")
	}
}

func TestProviderContract_RegisteredTypes(t *testing.T) {
	resp := providerSchema(t)
	if got := slices.Sorted(maps.Keys(resp.ResourceSchemas)); !slices.Equal(got, expectedResources) {
		t.Errorf("registered resources changed\n got: %v\nwant: %v", got, expectedResources)
	}
	if got := slices.Sorted(maps.Keys(resp.DataSourceSchemas)); !slices.Equal(got, expectedDataSources) {
		t.Errorf("registered data sources changed\n got: %v\nwant: %v", got, expectedDataSources)
	}
}

func TestProviderContract_NodeGroupPartitionStrategy(t *testing.T) {
	response := providerSchema(t)
	for _, testCase := range []struct {
		name     string
		schema   *tfprotov6.Schema
		optional bool
		computed bool
	}{
		{"resource", response.ResourceSchemas["unionai_node_groups"], true, false},
		{"data source", response.DataSourceSchemas["unionai_node_groups"], false, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			found := false
			walkAttributes(testCase.schema.Block, "", func(path string, attribute *tfprotov6.SchemaAttribute) {
				if path != "node_group.accelerator.partition_strategy" {
					return
				}
				found = true
				if !tftypes.String.Equal(attribute.Type) || attribute.Required ||
					attribute.Optional != testCase.optional || attribute.Computed != testCase.computed {
					t.Errorf("unexpected partition_strategy schema: %+v", attribute)
				}
			})
			if !found {
				t.Error("node_group.accelerator.partition_strategy is missing")
			}
		})
	}
}

func TestProviderContract_SecretsAreSensitive(t *testing.T) {
	resp := providerSchema(t)
	check := func(owner string, schema *tfprotov6.Schema) {
		walkAttributes(schema.Block, "", func(path string, attribute *tfprotov6.SchemaAttribute) {
			if secretAttributeName.MatchString(attribute.Name) && !attribute.Sensitive {
				t.Errorf("%s: attribute %q holds a credential and must be Sensitive", owner, path)
			}
		})
	}
	check("provider", resp.Provider)
	for name, schema := range resp.ResourceSchemas {
		check("resource "+name, schema)
	}
	for name, schema := range resp.DataSourceSchemas {
		check("data source "+name, schema)
	}
}

// TestProviderContract_Documented checks that the Registry has a page for everything the
// provider registers, and no page for something it does not.
func TestProviderContract_Documented(t *testing.T) {
	resp := providerSchema(t)
	root := filepath.Join("..", "..", "docs")

	check := func(kind, dir string, registered []string, undocumented []string) {
		pages := map[string]bool{}
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatalf("read docs/%s: %v", dir, err)
		}
		for _, entry := range entries {
			pages["unionai_"+strings.TrimSuffix(entry.Name(), ".md")] = true
		}
		for _, name := range registered {
			switch {
			case slices.Contains(undocumented, name):
				if pages[name] {
					t.Errorf("%s %s now has a page: remove it from undocumentedResources", kind, name)
				}
			case !pages[name]:
				t.Errorf("%s %s has no page at docs/%s/%s.md", kind, name, dir, strings.TrimPrefix(name, "unionai_"))
			}
			delete(pages, name)
		}
		for name := range pages {
			t.Errorf("docs/%s/%s.md documents a %s the provider does not register", dir, strings.TrimPrefix(name, "unionai_"), kind)
		}
	}
	check("resource", "resources", slices.Sorted(maps.Keys(resp.ResourceSchemas)), append(slices.Clone(undocumentedResources), deferredDocsAndExamples))
	check("data source", "data-sources", slices.Sorted(maps.Keys(resp.DataSourceSchemas)), nil)
}

// TestProviderContract_HasExample checks that examples/ uses every resource and data source at
// least once, so there is always a configuration to copy from and to validate against.
func TestProviderContract_HasExample(t *testing.T) {
	resp := providerSchema(t)

	var examples strings.Builder
	err := filepath.WalkDir(filepath.Join("..", "..", "examples"), func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".tf" {
			return err
		}
		content, err := os.ReadFile(path)
		examples.Write(content)
		examples.WriteByte('\n')
		return err
	})
	if err != nil {
		t.Fatalf("read examples: %v", err)
	}

	for name := range resp.ResourceSchemas {
		if name == deferredDocsAndExamples {
			continue
		}
		if !strings.Contains(examples.String(), `resource "`+name+`"`) {
			t.Errorf("no example under examples/ declares resource %q", name)
		}
	}
	for name := range resp.DataSourceSchemas {
		if !strings.Contains(examples.String(), `data "`+name+`"`) {
			t.Errorf("no example under examples/ declares data source %q", name)
		}
	}
}

// walkAttributes visits every attribute of a block, including those of nested attributes and
// nested blocks. path is dotted, for error messages.
func walkAttributes(block *tfprotov6.SchemaBlock, prefix string, visit func(path string, attribute *tfprotov6.SchemaAttribute)) {
	if block == nil {
		return
	}
	var walk func(prefix string, attributes []*tfprotov6.SchemaAttribute)
	walk = func(prefix string, attributes []*tfprotov6.SchemaAttribute) {
		for _, attribute := range attributes {
			visit(prefix+attribute.Name, attribute)
			if attribute.NestedType != nil {
				walk(prefix+attribute.Name+".", attribute.NestedType.Attributes)
			}
		}
	}
	walk(prefix, block.Attributes)
	for _, nested := range block.BlockTypes {
		walkAttributes(nested.Block, prefix+nested.TypeName+".", visit)
	}
}
