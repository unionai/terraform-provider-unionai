package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func fleetResourceForTest(t *testing.T, provider *fleetTestProvider) *deploymentValuesResource {
	t.Helper()
	r := &deploymentValuesResource{}
	var resp resource.ConfigureResponse
	r.Configure(t.Context(), resource.ConfigureRequest{ProviderData: provider.fleetContext}, &resp)
	checkFleetNoDiagnostics(t, resp.Diagnostics)
	return r
}

func fleetResourceState(t *testing.T, r *deploymentValuesResource, org, cluster, view, yaml string) tfsdk.State {
	t.Helper()
	var response resource.SchemaResponse
	r.Schema(t.Context(), resource.SchemaRequest{}, &response)
	model := deploymentValuesModel{
		ID: valuesString(org + "/" + cluster), Org: valuesString(org), Cluster: valuesString(cluster), View: valuesString(view),
		ValuesYAML:                       fleetYAMLDocumentValue{StringValue: valuesString(yaml)},
		Edits:                            types.ListValueMust(fleetEditObjectType, nil),
		deploymentValuesRevisionMetadata: unknownDeploymentValuesRevision(),
	}
	model.Revision = types.Int64Value(1)
	state := tfsdk.State{Schema: response.Schema}
	checkFleetNoDiagnostics(t, state.Set(t.Context(), model))
	return state
}

func valuesString(value string) types.String {
	if value == "" {
		return types.StringNull()
	}
	return types.StringValue(value)
}

func checkFleetNoDiagnostics(t *testing.T, actual diag.Diagnostics) {
	t.Helper()
	if actual.HasError() {
		t.Fatalf("unexpected provider diagnostics: %v", actual)
	}
}

func assertFleetDiagnostic(t *testing.T, diagnostics diag.Diagnostics, severity diag.Severity, summary string, details ...string) {
	t.Helper()
	for _, entry := range diagnostics {
		if entry.Severity() == severity && entry.Summary() == summary {
			for _, detail := range details {
				if !strings.Contains(entry.Detail(), detail) {
					t.Errorf("diagnostic %q missing detail %q: %s", summary, detail, entry.Detail())
				}
			}
			return
		}
	}
	t.Errorf("expected diagnostic %q in %v", summary, diagnostics)
}

func assertNoFleetSecret(t *testing.T, diagnostics diag.Diagnostics) {
	t.Helper()
	for _, entry := range diagnostics {
		if strings.Contains(entry.Summary(), "SENTINEL_SECRET") || strings.Contains(entry.Detail(), "SENTINEL_SECRET") {
			t.Fatal("provider diagnostic exposed the secret value")
		}
	}
}

func TestDeploymentValuesResource_DisallowedStateOperations(t *testing.T) {
	fake, p := startFakeFleet(t, "acme")
	r := fleetResourceForTest(t, p)
	state := fleetResourceState(t, r, "other", "prod", "", fakeFleetBaseYAML)
	updated := fleetResourceState(t, r, "other", "prod", "", fleetYAMLWithReplicas(30))

	read := resource.ReadResponse{State: state}
	r.Read(t.Context(), resource.ReadRequest{State: state}, &read)
	assertFleetDiagnostic(t, read.Diagnostics, diag.SeverityError, "Union.ai org is not allowed")

	update := resource.UpdateResponse{State: state}
	r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan(updated)}, &update)
	assertFleetDiagnostic(t, update.Diagnostics, diag.SeverityError, "Union.ai org is not allowed")

	deleted := resource.DeleteResponse{State: state}
	r.Delete(t.Context(), resource.DeleteRequest{State: state}, &deleted)
	assertFleetDiagnostic(t, deleted.Diagnostics, diag.SeverityError, "Union.ai org is not allowed")

	imported := resource.ImportStateResponse{State: state}
	r.ImportState(t.Context(), resource.ImportStateRequest{ID: "other/prod"}, &imported)
	assertFleetDiagnostic(t, imported.Diagnostics, diag.SeverityError, "Union.ai org is not allowed")

	reads, writes := fake.requests()
	if len(reads)+len(writes) != 0 {
		t.Fatal("operations on a disallowed organization reached Fleet")
	}
}

func TestDeploymentValuesResource_Warnings(t *testing.T) {
	set := fleet.ValuesEditOp_VALUES_EDIT_OP_SET
	t.Run("changed and dropped retained edits", func(t *testing.T) {
		fake, p := startFakeFleet(t)
		r := fleetResourceForTest(t, p)
		edits := []*fleet.ValuesEdit{
			{Path: []string{"prior"}, Op: set, ValueYaml: "SENTINEL_SECRET"},
			{Path: []string{"replicas"}, Op: set, ValueYaml: "50"},
		}
		fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) {
			document, err := applyFakeFleetEdits(target.generated, edits)
			if err != nil {
				t.Fatal(err)
			}
			intent, err := fakeFleetIntentFingerprint(edits)
			if err != nil {
				t.Fatal(err)
			}
			prior := target.current()
			prior.UserEdits, prior.IntentFingerprint = edits, intent
			prior.ValuesYaml, prior.ValuesFingerprint = string(document.YAML), document.Fingerprint
			target.record(prior)
		})
		state := fleetResourceState(t, r, "acme", "prod", "", fakeFleetBaseYAML)
		resp := resource.CreateResponse{State: state}
		r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &resp)
		checkFleetNoDiagnostics(t, resp.Diagnostics)
		assertFleetDiagnostic(t, resp.Diagnostics, diag.SeverityWarning, "Existing Fleet edits changed", `"prior"`, `"replicas"`)
		assertNoFleetSecret(t, resp.Diagnostics)

		again := resource.CreateResponse{State: state}
		r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &again)
		checkFleetNoDiagnostics(t, again.Diagnostics)
		if len(again.Diagnostics.Warnings()) != 0 {
			t.Fatalf("unchanged retained edits raised warnings: %v", again.Diagnostics)
		}
	})

	t.Run("rendered values divergence", func(t *testing.T) {
		for _, view := range []string{fleetValuesView, fleetFullValuesView} {
			t.Run(view, func(t *testing.T) {
				fake, p := startFakeFleet(t)
				r := fleetResourceForTest(t, p)
				firstRender := mustFleetDocument(t, fakeFleetBaseYAML+"templateOnly: SENTINEL_SECRET\n")
				nextRender := mustFleetDocument(t, fakeFleetBaseYAML+"templateOnly: SENTINEL_SECRET\nnewKey: true\n")
				fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) { target.nextGenerated = &firstRender })
				document := fleetYAMLWithReplicas(20)
				if view == fleetFullValuesView {
					document = "settings: {mode: null, chartOnly: true}\nreplicas: 20\nfeature: true\n"
				}
				state := fleetResourceState(t, r, "acme", "prod", view, document)
				created := resource.CreateResponse{State: state}
				r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &created)
				checkFleetDivergenceWarning(t, created.Diagnostics, view)

				fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) { target.nextGenerated = &nextRender })
				plan := fleetResourceState(t, r, "acme", "prod", view, strings.Replace(document, "20", "30", 1))
				updated := resource.UpdateResponse{State: created.State}
				r.Update(t.Context(), resource.UpdateRequest{State: created.State, Plan: tfsdk.Plan(plan)}, &updated)
				checkFleetDivergenceWarning(t, updated.Diagnostics, view)

				before := fake.snapshot(fakeFleetTargetKey)
				beforeReads, beforeWrites := fake.requests()
				deleted := resource.DeleteResponse{State: updated.State}
				r.Delete(t.Context(), resource.DeleteRequest{State: updated.State}, &deleted)
				checkFleetNoDiagnostics(t, deleted.Diagnostics)
				assertFleetDiagnostic(t, deleted.Diagnostics, diag.SeverityWarning, "Fleet values detached from Terraform state", fakeFleetTargetKey, "retained edits remain")
				reads, writes := fake.requests()
				if len(reads) != len(beforeReads) || len(writes) != len(beforeWrites) ||
					fake.snapshot(fakeFleetTargetKey).GetRevision() != before.GetRevision() {
					t.Fatal("Delete called Fleet or changed the target")
				}
			})
		}
	})
}

func checkFleetDivergenceWarning(t *testing.T, diagnostics diag.Diagnostics, view string) {
	t.Helper()
	checkFleetNoDiagnostics(t, diagnostics)
	assertNoFleetSecret(t, diagnostics)
	if view == fleetValuesView {
		assertFleetDiagnostic(t, diagnostics, diag.SeverityWarning, "Fleet rendered values differ from the submitted document", "Review the drift")
	} else if entries := diagnostics.Warnings(); len(entries) != 0 {
		t.Fatalf("unexpected warnings for FULL_VALUES: %v", entries)
	}
}

func TestChangedOrDroppedFleetEditPaths_DottedKeysAndEquivalentValues(t *testing.T) {
	set := fleet.ValuesEditOp_VALUES_EDIT_OP_SET
	prior := []*fleet.ValuesEdit{
		{Path: []string{"a.b"}, Op: set, ValueYaml: "SENTINEL_SECRET"},
		{Path: []string{"a", "b"}, Op: set, ValueYaml: "{one: true, two: ~}"},
	}
	updated := []*fleet.ValuesEdit{
		{Path: []string{"a", "b"}, Op: set, ValueYaml: "two: null\none: TRUE"},
	}
	if changed := changedOrDroppedFleetEditPaths(prior, updated); !slices.Equal(changed, []string{`["a.b"]`}) {
		t.Fatalf("unexpected changed paths: %v", changed)
	}
}

func TestDeploymentValuesResource_ImportFailedRender(t *testing.T) {
	fake, p := startFakeFleet(t)
	r := fleetResourceForTest(t, p)
	injectFleetRenderFailure(t, fake)
	state := fleetResourceState(t, r, "acme", "prod", "", fleetYAMLWithReplicas(30))
	failed := resource.UpdateResponse{State: state}
	r.Update(t.Context(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan(state)}, &failed)
	assertFleetDiagnostic(t, failed.Diagnostics, diag.SeverityError, "Fleet deployment values render failed")
	p.resources = []func() resource.Resource{NewDeploymentValuesResource}
	server, err := providerserver.NewProtocol6WithError(p)()
	checkFleetYAMLNoError(t, err)
	const typeName = "unionai_deployment_values"
	configured, err := server.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{
		Config: &tfprotov6.DynamicValue{JSON: []byte(`{"api_key":null,"org":null,"allowed_orgs":null}`)},
	})
	checkFleetYAMLNoError(t, err)
	if len(configured.Diagnostics) != 0 {
		t.Fatalf("unexpected configure diagnostics: %v", configured.Diagnostics)
	}
	imported, err := server.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: typeName, ID: fakeFleetTargetKey})
	checkFleetYAMLNoError(t, err)
	if len(imported.Diagnostics) != 0 || len(imported.ImportedResources) != 1 {
		t.Fatalf("expected to import one deployment: %v", imported.Diagnostics)
	}
	entry := imported.ImportedResources[0]
	read, err := server.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: entry.State, Private: entry.Private})
	checkFleetYAMLNoError(t, err)
	if len(read.Diagnostics) != 1 || read.Diagnostics[0].Severity != tfprotov6.DiagnosticSeverityWarning ||
		read.Diagnostics[0].Summary != "Imported deployment with failed Fleet values render" {
		t.Fatalf("expected warning about the imported render failure: %v", read.Diagnostics)
	}
	state.Raw, err = read.NewState.Unmarshal(state.Schema.Type().TerraformType(t.Context()))
	checkFleetYAMLNoError(t, err)
	var model deploymentValuesModel
	checkFleetNoDiagnostics(t, state.Get(t.Context(), &model))
	if !model.ValuesYAML.IsNull() || !model.View.IsNull() || model.Revision.ValueInt64() != 2 ||
		model.ValuesRenderState.ValueString() != "FAILURE" || !model.ValuesFingerprint.Equal(types.StringValue("")) {
		t.Fatal("failed-render import should record the revision and a null YAML document")
	}
	secondRead, err := server.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: read.NewState, Private: read.Private})
	checkFleetYAMLNoError(t, err)
	if len(secondRead.Diagnostics) != 0 {
		t.Fatalf("the failed-render import warning repeated on refresh: %v", secondRead.Diagnostics)
	}
	_, writes := fake.requests()
	if len(writes) != 1 {
		t.Fatal("import wrote to Fleet")
	}
}

func TestDeploymentValuesResource_ErrorMappingAndMetadata(t *testing.T) {
	fake, p := startFakeFleet(t)
	r := fleetResourceForTest(t, p)
	for _, id := range []string{"", "/prod", "acme/", "acme/prod/foo", "prod:unknown", "prod:edits:edits", "acme:x/prod", ":edits"} {
		resp := resource.ImportStateResponse{}
		r.ImportState(t.Context(), resource.ImportStateRequest{ID: id}, &resp)
		assertFleetDiagnostic(t, resp.Diagnostics, diag.SeverityError, "Invalid deployment values import ID")
	}
	cases := []struct {
		cluster, diagnostic, detail string
		setup                       func(*fakeFleetTarget)
	}{
		{"missing", "Fleet-managed deployment not found", fleetClustersDocs, nil},
		{"uninit", "Deployment values are not initialized", "acme/uninit", nil},
		{"prod", "Fleet deployment values access denied", "custom_cloud_configuration", func(target *fakeFleetTarget) {
			target.permissionError = "ACTION_MANAGE_CLUSTER is required"
		}},
		{"prod", "Stored templates are required for deployment values", "stored deployment templates", func(target *fakeFleetTarget) {
			target.permissionError = ""
			target.embeddedTemplates = true
		}},
		{"prod", "Fleet rejected deployment values", "chart union 1.2.3: invalid setting at replicas", func(target *fakeFleetTarget) {
			target.embeddedTemplates = false
			target.nextUpdateError = status.Error(codes.InvalidArgument, "chart union 1.2.3: invalid setting at replicas")
		}},
		{"prod", "Fleet deployment values precondition failed", "chart union 1.2.3 has no published values snapshot", func(target *fakeFleetTarget) {
			target.nextUpdateError = status.Error(codes.FailedPrecondition, "chart union 1.2.3 has no published values snapshot")
		}},
		{"prod", "Fleet deployment values service unavailable", "values validation could not run; retry", func(target *fakeFleetTarget) {
			target.nextUpdateError = status.Error(codes.Unavailable, "values validation could not run; retry")
		}},
	}
	for _, test := range cases {
		t.Run(test.diagnostic, func(t *testing.T) {
			if test.setup != nil {
				fake.changeTarget(t, fakeFleetTargetKey, test.setup)
			}
			state := fleetResourceState(t, r, "acme", test.cluster, "", fakeFleetBaseYAML)
			resp := resource.CreateResponse{State: state}
			r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &resp)
			assertFleetDiagnostic(t, resp.Diagnostics, diag.SeverityError, test.diagnostic, test.detail)
		})
	}

	var metadata deploymentValuesRevisionMetadata
	var diags diag.Diagnostics
	metadata.setRevision(t.Context(), &fleet.DeploymentRevision{
		Revision: 1, State: fleet.DeploymentRevisionState(1024), Cause: fleet.DeploymentRevisionCause_DEPLOYMENT_REVISION_CAUSE_UNSPECIFIED,
	}, &diags)
	checkFleetNoDiagnostics(t, diags)
	if metadata.RevisionState.ValueString() != "1024" || !metadata.RevisionCause.Equal(types.StringValue("")) ||
		!metadata.ValuesRenderState.Equal(types.StringValue("")) || metadata.UserEditPaths.IsNull() ||
		len(metadata.UserEditPaths.Elements()) != 0 {
		t.Fatal("unexpected enum fallback or empty edit paths representation")
	}
}

func TestDeploymentValuesResource_ValidationDiagnosticRedactsYAML(t *testing.T) {
	fake, p := startFakeFleet(t)
	r := fleetResourceForTest(t, p)
	state := fleetResourceState(t, r, "acme", "prod", "", "password: [SENTINEL_SECRET:\n")
	var validation resource.ValidateConfigResponse
	r.ValidateConfig(t.Context(), resource.ValidateConfigRequest{Config: tfsdk.Config(state)}, &validation)
	assertFleetDiagnostic(t, validation.Diagnostics, diag.SeverityError, "Invalid deployment values YAML")
	assertNoFleetSecret(t, validation.Diagnostics)
	created := resource.CreateResponse{State: state}
	r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan(state)}, &created)
	assertFleetDiagnostic(t, created.Diagnostics, diag.SeverityError, "Invalid deployment values YAML")
	assertNoFleetSecret(t, created.Diagnostics)
	reads, writes := fake.requests()
	if len(reads)+len(writes) != 0 {
		t.Fatal("invalid YAML reached Fleet")
	}
}
