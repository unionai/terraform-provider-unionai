package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/protobuf/proto"
)

const (
	fleetValuesAddress = "unionai_deployment_values.test"
	fakeFleetTargetKey = "acme/prod"
)

func fleetValuesConfig(cluster, org, view, values string) string {
	var config strings.Builder
	fmt.Fprintf(&config, "resource %q %q {\n  cluster = %q\n", "unionai_deployment_values", "test", cluster)
	if org != "" {
		fmt.Fprintf(&config, "  org = %q\n", org)
	}
	if view != "" {
		fmt.Fprintf(&config, "  view = %q\n", view)
	}
	if values != "" {
		fmt.Fprintf(&config, "  values_yaml = %q\n", values)
	}
	return config.String() + "}\n"
}

func fleetYAMLWithReplicas(count int) string {
	return fmt.Sprintf("feature: true\nreplicas: %d\nsettings:\n  mode: null\n", count)
}

func TestDeploymentValuesResource_Lifecycle(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	initial := "# formatted by the user\nsettings: {mode: ~}\nfeature: TRUE\nreplicas: 0x18\n"
	reordered := "replicas: 24\nsettings:\n  mode: null\nfeature: true\n"
	updated := fleetYAMLWithReplicas(30)
	var afterUpdate *fleet.DeploymentRevision
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if !proto.Equal(fake.snapshot(fakeFleetTargetKey), afterUpdate) {
				return fmt.Errorf("destroy changed the Fleet revision")
			}
			_, writes := fake.requests()
			if len(writes) != 2 {
				return fmt.Errorf("got %d Fleet writes, want create and update only", len(writes))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: fleetValuesConfig("prod", "", "", initial),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(fleetValuesAddress, "id", fakeFleetTargetKey),
					resource.TestCheckResourceAttr(fleetValuesAddress, "org", "acme"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "values_yaml", initial),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "2"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision_state", "PENDING"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision_cause", "USER_UPDATE"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "values_render_state", "SUCCESS"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "chart_name", "union"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "chart_version", "1.2.3"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.0", "replicas"),
					func(*terraform.State) error {
						reads, writes := fake.requests()
						if len(reads) == 0 || len(writes) != 1 {
							return fmt.Errorf("expected a read before the first write, got %d reads and %d writes", len(reads), len(writes))
						}
						write := writes[0]
						if reads[0].GetView() != fleet.ValuesView_VALUES_VIEW_FLEET_VALUES ||
							write.GetDocument().GetView() != fleet.ValuesView_VALUES_VIEW_FLEET_VALUES ||
							write.GetDocument().GetValuesYaml() != initial || write.GetValuesYaml() != "" || write.GetExpectedRevision() != 1 {
							return fmt.Errorf("create did not send the submitted document and revision using the default view")
						}
						return nil
					},
				),
			},
			{
				Config:   fleetValuesConfig("prod", "", "", reordered),
				PlanOnly: true,
			},
			{
				Config: fleetValuesConfig("prod", "", "", updated),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "3"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.#", "1"),
					func(*terraform.State) error {
						afterUpdate = fake.snapshot(fakeFleetTargetKey)
						_, writes := fake.requests()
						if len(writes) != 2 || writes[1].GetExpectedRevision() != 2 {
							return fmt.Errorf("update did not use revision 2 from Terraform state")
						}
						return nil
					},
				),
			},
			{
				ResourceName: fleetValuesAddress, ImportState: true, ImportStateId: fakeFleetTargetKey,
				ImportStateVerify: true,
			},
			{
				ResourceName: fleetValuesAddress, ImportState: true, ImportStateId: "prod",
				ImportStateVerify: true,
			},
			{
				Config: fleetValuesConfig("prod", "", "", updated), Destroy: true,
			},
			{
				ResourceName: fleetValuesAddress, ImportState: true, ImportStateId: fakeFleetTargetKey,
				ImportStatePersist: true,
			},
			{
				Config:   fleetValuesConfig("prod", "", "", "# post-import formatting\n"+updated),
				PlanOnly: true,
			},
		},
	})
}

func TestDeploymentValuesResource_UnchangedRevision(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	prior := fake.snapshot(fakeFleetTargetKey)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: fleetValuesConfig("prod", "", fleetValuesView, fakeFleetBaseYAML),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "1"),
				resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.#", "0"),
				func(*terraform.State) error {
					if !proto.Equal(prior, fake.snapshot(fakeFleetTargetKey)) {
						return fmt.Errorf("an unchanged document changed the stored Fleet revision")
					}
					_, writes := fake.requests()
					if len(writes) != 1 || writes[0].GetExpectedRevision() != 1 {
						return fmt.Errorf("create should save against revision 1 exactly once")
					}
					return nil
				},
			),
		}},
	})
}

func TestDeploymentValuesResource_FullValuesView(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	fullYAML := func(replicas int) string {
		return fmt.Sprintf("settings: {chartOnly: true, mode: null}\nfeature: true\nreplicas: %d\n", replicas)
	}
	configStep := func(replicas, revision, writes int) resource.TestStep {
		full := mustFleetDocument(t, fullYAML(replicas)).Fingerprint
		rendered := mustFleetDocument(t, fleetYAMLWithReplicas(replicas)).Fingerprint
		return resource.TestStep{
			Config: fleetValuesConfig("prod", "acme", fleetFullValuesView, fullYAML(replicas)),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(fleetValuesAddress, "revision", fmt.Sprint(revision)),
				resource.TestCheckResourceAttr(fleetValuesAddress, "values_fingerprint", rendered),
				resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.#", "1"),
				resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.0", "replicas"),
				func(*terraform.State) error {
					reads, requests := fake.requests()
					if len(reads) == 0 || reads[len(reads)-1].GetView() != fleet.ValuesView_VALUES_VIEW_FULL_VALUES {
						return fmt.Errorf("expected Fleet FULL_VALUES read")
					}
					if len(requests) != writes || requests[writes-1].GetDocument().GetView() != fleet.ValuesView_VALUES_VIEW_FULL_VALUES {
						return fmt.Errorf("expected %d writes, with FULL_VALUES on the latest", writes)
					}
					return nil
				},
			),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan(), fleetFingerprintDrift{before: rendered, after: full}},
			},
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			_, writes := fake.requests()
			if len(writes) != 2 {
				return fmt.Errorf("unchanged FULL_VALUES plans must not write again, got %d total writes", len(writes))
			}
			return nil
		},
		Steps: []resource.TestStep{configStep(18, 2, 1), configStep(20, 3, 2)},
	})
}

type fleetFingerprintDrift struct{ before, after string }

func (check fleetFingerprintDrift) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, drift := range req.Plan.ResourceDrift {
		if drift.Address != fleetValuesAddress {
			continue
		}
		before, _ := drift.Change.Before.(map[string]any)
		after, _ := drift.Change.After.(map[string]any)
		if before["values_fingerprint"] == check.before && after["values_fingerprint"] == check.after &&
			before["revision"] == after["revision"] {
			return
		}
	}
	resp.Error = fmt.Errorf("expected the refresh to project the Fleet fingerprint into FULL_VALUES for the same revision")
}

func TestDeploymentValuesResource_DriftAndTargetRemoval(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	config := fleetValuesConfig("prod", "", "", fakeFleetBaseYAML)
	drift := mustFleetDocument(t, fleetYAMLWithReplicas(99))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) { advanceFakeFleetRevision(target, drift) })
				},
				Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(fleetValuesAddress, plancheck.ResourceActionUpdate),
				}},
			},
			{
				Config: config,
				Check:  resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "3"),
			},
			{
				PreConfig: func() { fake.removeTarget(fakeFleetTargetKey) },
				Config:    config, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(fleetValuesAddress, plancheck.ResourceActionCreate),
				}},
			},
		},
	})
}

func TestDeploymentValuesResource_RevisionConflict(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	concurrent := mustFleetDocument(t, fleetYAMLWithReplicas(99))
	desired := fleetValuesConfig("prod", "", "", fleetYAMLWithReplicas(30))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: fleetValuesConfig("prod", "", "", fakeFleetBaseYAML)},
			{
				PreConfig: func() {
					fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) {
						target.beforeUpdate = func(target *fakeFleetTarget) { advanceFakeFleetRevision(target, concurrent) }
					})
				},
				Config:      desired,
				ExpectError: regexp.MustCompile("Fleet deployment revision conflict"),
			},
			{
				PreConfig: func() {
					if got := fake.snapshot(fakeFleetTargetKey); got.GetRevision() != 2 || got.GetValuesFingerprint() != concurrent.Fingerprint {
						t.Fatal("conflicting Terraform write changed the concurrent revision")
					}
					_, writes := fake.requests()
					if len(writes) != 2 || writes[1].GetExpectedRevision() != 1 {
						t.Fatal("expected one stale update attempt and no automatic retry")
					}
				},
				Config: desired,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "3"),
					func(*terraform.State) error {
						_, writes := fake.requests()
						if len(writes) != 3 || writes[2].GetExpectedRevision() != 2 {
							return fmt.Errorf("new Terraform plan did not use the refreshed revision")
						}
						return nil
					},
				),
			},
		},
	})
}

func injectFleetRenderFailure(t *testing.T, fake *fakeFleetServer) {
	t.Helper()
	fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) {
		target.nextRenderFailure = &fleet.ValuesRenderStatus{
			State:      fleet.ValuesRenderState_VALUES_RENDER_STATE_FAILURE,
			ReasonCode: "test_template_failure",
			Message:    "Chart values generation failed.",
		}
	})
}

func TestDeploymentValuesResource_PersistedRenderFailureOnCreate(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	config := fleetValuesConfig("prod", "", "", fleetYAMLWithReplicas(25))
	config = strings.TrimSuffix(config, "}\n") + "  lifecycle {\n    prevent_destroy = true\n  }\n}\n"
	injectFleetRenderFailure(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`(?s)Fleet deployment values render failed.*saved revision 2.*test_template_failure.*Chart values generation failed`)},
			{
				Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(fleetValuesAddress, plancheck.ResourceActionCreate),
				}},
			},
		},
	})
	got := fake.snapshot(fakeFleetTargetKey)
	if got.GetRevision() != 2 || !fleetRenderFailed(got) || got.GetValuesYaml() != "" || len(got.GetUserEdits()) != 1 {
		t.Fatal("the failed render should persist a revision with edits and empty rendered values")
	}
}

func TestDeploymentValuesResource_PersistedRenderFailureOnUpdate(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	updated := fleetValuesConfig("prod", "", "", fleetYAMLWithReplicas(25))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: fleetValuesConfig("prod", "", "", fakeFleetBaseYAML)},
			{
				PreConfig:   func() { injectFleetRenderFailure(t, fake) },
				Config:      updated,
				ExpectError: regexp.MustCompile(`(?s)Fleet deployment values render failed.*saved revision 2.*test_template_failure.*Chart values generation failed`),
			},
			{
				Config: updated, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(fleetValuesAddress, plancheck.ResourceActionUpdate),
					fleetFailedStateBeforePlan{},
				}},
			},
			{Config: updated, ExpectError: regexp.MustCompile(`(?s)Fleet revision has no rendered values.*Use explicit Fleet values edits`)},
		},
	})
	_, writes := fake.requests()
	if len(writes) != 3 || writes[2].GetExpectedRevision() != 2 {
		t.Fatal("retry did not send the persisted failed revision as expected_revision")
	}
}

type fleetFailedStateBeforePlan struct{}

func (fleetFailedStateBeforePlan) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, change := range req.Plan.ResourceChanges {
		if change.Address != fleetValuesAddress {
			continue
		}
		prior, _ := change.Change.Before.(map[string]any)
		if fmt.Sprint(prior["revision"]) == "2" && prior["revision_state"] == "FAILED" &&
			prior["values_render_state"] == "FAILURE" && prior["values_fingerprint"] == "" &&
			prior["values_render_reason_code"] == "test_template_failure" &&
			prior["values_render_message"] == "Chart values generation failed." {
			return
		}
		resp.Error = fmt.Errorf("expected failed revision 2 before refresh, got revision %v, state %v, render state %v, fingerprint %v, reason %v",
			prior["revision"], prior["revision_state"], prior["values_render_state"], prior["values_fingerprint"], prior["values_render_reason_code"])
		return
	}
	resp.Error = fmt.Errorf("Terraform state did not retain the failed revision before refresh")
}

func TestDeploymentValuesResource_Validation(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	inputFromResource := strings.TrimSuffix(fleetValuesConfig("prod", "", "", ""), "}\n") + `
  values_yaml = terraform_data.bad.output
}
resource "terraform_data" "bad" {
  input = "{}"
}
`
	for _, test := range []struct {
		name, config, diagnostic string
	}{
		{"missing", fleetValuesConfig("prod", "", "", ""), "Deployment values YAML required"},
		{"empty mapping", fleetValuesConfig("prod", "", "", "{}"), "non-empty mapping"},
		{"duplicate key", fleetValuesConfig("prod", "", "", "x: 1\nx: 2"), "duplicate mapping key"},
		{"anchor", fleetValuesConfig("prod", "", "", "x: &value 1"), "YAML anchors and aliases"},
		{"timestamp", fleetValuesConfig("prod", "", "", "x: 2001-12-14"), "quote the value to preserve it"},
		{"view", fleetValuesConfig("prod", "", "SOMETHING_ELSE", fakeFleetBaseYAML), "FLEET_VALUES"},
		{"non-idempotent newline", fleetValuesConfig("prod", "", "", "a: \"\\n\"\n"), "round-tripped"},
		{"control character", fleetValuesConfig("prod", "", "", "a: \"ok\\u0085\"\n"), "unsupported control"},
		{"unknown until apply", inputFromResource, "non-empty mapping"},
	} {
		t.Run(test.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: test.config, ExpectError: regexp.MustCompile(test.diagnostic)}},
			})
		})
	}
	reads, writes := fake.requests()
	if len(reads)+len(writes) != 0 {
		t.Fatal("invalid configuration reached Fleet")
	}
}

func TestDeploymentValuesResource_DisallowedOrg(t *testing.T) {
	fake, factories := newFleetTestServer(t, "acme")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config:      fleetValuesConfig("prod", "other", "", fakeFleetBaseYAML),
			ExpectError: regexp.MustCompile("Union.ai org is not allowed"),
		}},
	})
	reads, writes := fake.requests()
	if len(reads)+len(writes) != 0 {
		t.Fatal("disallowed organization reached Fleet")
	}
}

func TestDeploymentValuesResource_TraceLogRedactsYAML(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "terraform-trace.log")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "TRACE")
	t.Setenv("TF_LOG_PATH", logPath)

	_, factories := newFleetTestServer(t)
	initial := "feature: true\nreplicas: 20\nsecret: SENTINEL_SECRET\nsettings:\n  mode: null\n"
	reordered := "settings: {mode: ~}\nsecret: SENTINEL_SECRET\nreplicas: 0x14\nfeature: TRUE\n"
	updated := "feature: true\nreplicas: 24\nsecret: SENTINEL_SECRET\nsettings:\n  mode: null\n"

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: fleetValuesConfig("prod", "", "", initial)},
			{Config: fleetValuesConfig("prod", "", "", reordered), PlanOnly: true},
			{Config: fleetValuesConfig("prod", "", "", updated)},
		},
	})

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read trace log: %v", err)
	}
	logs := string(data)
	if !strings.Contains(logs, "Calling provider defined type-based SemanticEquals") {
		t.Fatal("expected framework TRACE logs to include SemanticEquals calls")
	}
	if !strings.Contains(logs, "tf_value_type=<sensitive>") {
		t.Fatal("expected framework TRACE logs to redact values_yaml as <sensitive>")
	}
	if strings.Contains(logs, "SENTINEL_SECRET") {
		t.Fatal("Terraform provider TRACE log exposed sensitive values_yaml")
	}
}

func TestDeploymentValuesResource_ImportWithExplicitDefaultView(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:             fleetValuesConfig("prod", "", fleetValuesView, fakeFleetBaseYAML),
				ResourceName:       fleetValuesAddress,
				ImportState:        true,
				ImportStateId:      fakeFleetTargetKey,
				ImportStatePersist: true,
			},
			{
				Config: fleetValuesConfig("prod", "", fleetValuesView, "# equivalent formatting\n"+fakeFleetBaseYAML),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(fleetValuesAddress, "view", fleetValuesView),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "1"),
					func(*terraform.State) error {
						_, writes := fake.requests()
						if len(writes) != 0 {
							return fmt.Errorf("changing view from null to FLEET_VALUES sent %d writes, want 0", len(writes))
						}
						return nil
					},
				),
			},
		},
	})
}

func TestFakeFleetValues_PreservesTrailingNewline(t *testing.T) {
	base := mustFleetDocument(t, fakeFleetBaseYAML)
	submitted := mustFleetDocument(t, fakeFleetBaseYAML+"script: \"a\\n\"\n")
	edits, err := diffFakeFleetDocuments(base, submitted)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := applyFakeFleetEdits(base, edits)
	if err != nil {
		t.Fatal(err)
	}
	if string(rendered.YAML) != string(submitted.YAML) {
		t.Fatalf("fake document diff lost trailing newline:\ngot:\n%s\nwant:\n%s", rendered.YAML, submitted.YAML)
	}
}
