package provider

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/unionai/cloud/gen/pb-go/fleet"
	"google.golang.org/protobuf/proto"
)

func editValuesConfig(edits ...*fleet.ValuesEdit) string {
	var blocks strings.Builder
	for _, edit := range edits {
		segments := make([]string, len(edit.GetPath()))
		for index, segment := range edit.GetPath() {
			segments[index] = fmt.Sprintf("%q", segment)
		}
		fmt.Fprintf(&blocks, "  edit {\n    op = %q\n    path = [%s]\n",
			strings.TrimPrefix(edit.GetOp().String(), "VALUES_EDIT_OP_"), strings.Join(segments, ", "))
		if edit.GetValueYaml() != "" {
			fmt.Fprintf(&blocks, "    value_yaml = %q\n", edit.GetValueYaml())
		}
		blocks.WriteString("  }\n")
	}
	return valuesConfigWith(blocks.String())
}

func valuesConfigWith(body string) string {
	return strings.TrimSuffix(fleetValuesConfig("prod", "", "", ""), "}\n") + body + "}\n"
}

func fleetSet(value string, path ...string) *fleet.ValuesEdit {
	return &fleet.ValuesEdit{Op: fleet.ValuesEditOp_VALUES_EDIT_OP_SET, Path: path, ValueYaml: value}
}

func fleetRemove(path ...string) *fleet.ValuesEdit {
	return &fleet.ValuesEdit{Op: fleet.ValuesEditOp_VALUES_EDIT_OP_REMOVE, Path: path}
}

func fleetReset(path ...string) *fleet.ValuesEdit {
	return &fleet.ValuesEdit{Op: fleet.ValuesEditOp_VALUES_EDIT_OP_RESET, Path: path}
}

func editFakeFleetOutOfBand(t *testing.T, fake *fakeFleetServer, edits ...*fleet.ValuesEdit) {
	t.Helper()
	fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) {
		prior := target.current()
		next, err := target.updateEdits(prior, edits)
		if err != nil {
			t.Fatal(err)
		}
		if next.GetRevision() != prior.GetRevision() {
			target.record(next)
		}
	})
}

func checkFleetEditWrite(fake *fakeFleetServer, count int, expectedRevision uint64, want ...*fleet.ValuesEdit) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, writes := fake.requests()
		if len(writes) != count {
			return fmt.Errorf("Fleet write count is %d, want %d", len(writes), count)
		}
		last := writes[count-1]
		if last.GetExpectedRevision() != expectedRevision ||
			!proto.Equal(last.GetEdits(), &fleet.EditsChange{Edits: want}) || last.GetValuesYaml() != "" {
			return fmt.Errorf("Fleet write %d did not contain the expected edit batch against revision %d", count, expectedRevision)
		}
		return nil
	}
}

func TestDeploymentValuesEdits_Lifecycle(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	unrelated := fleetSet("true", "external")
	editFakeFleetOutOfBand(t, fake, fleetSet("40", "replicas"), unrelated)
	literal := fleetSet("literal", "annotations", "example.com/key")
	nested := fleetSet("nested", "annotations", "example", "com/key")
	null := fleetSet("null", "nullable")
	remove := fleetRemove("feature")
	reset := fleetReset("replicas")
	initial := editValuesConfig(literal, nested, null, remove, reset)
	reordered := editValuesConfig(nested, literal, null, remove, reset)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			_, writes := fake.requests()
			if len(writes) != 3 || fake.snapshot(fakeFleetTargetKey).GetRevision() != 5 {
				return fmt.Errorf("destroy modified Fleet values")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: initial,
				Check: resource.ComposeTestCheckFunc(
					checkFleetEditWrite(fake, 1, 2, literal, nested, null, remove, reset),
					resource.TestCheckNoResourceAttr(fleetValuesAddress, "values_yaml"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.0.path.1", "example.com/key"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.2.value_yaml", "null"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.4.op", "RESET"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "user_edit_paths.#", "5"),
					func(*terraform.State) error {
						rendered := fake.snapshot(fakeFleetTargetKey).GetValuesYaml()
						for _, text := range []string{"replicas: 16", "example.com/key: literal", "com/key: nested", "nullable: null", "external: true"} {
							if !strings.Contains(rendered, text) {
								return fmt.Errorf("rendered values missing %q", text)
							}
						}
						if strings.Contains(rendered, "feature:") {
							return fmt.Errorf("REMOVE left feature in rendered values")
						}
						return nil
					},
				),
			},
			{Config: editValuesConfig(literal, nested, fleetSet("~", "nullable"), remove, reset), PlanOnly: true},
			{
				Config: reordered,
				Check: resource.ComposeTestCheckFunc(
					checkFleetEditWrite(fake, 2, 3, nested, literal, null, remove, reset),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "3"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.0.path.1", "example"),
				),
			},
			{
				PreConfig: func() { editFakeFleetOutOfBand(t, fake, fleetSet("24", "replicas")) },
				Config:    editValuesConfig(nested, literal, null),
				Check: resource.ComposeTestCheckFunc(
					checkFleetEditWrite(fake, 3, 4, nested, literal, null, fleetReset("feature")),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.#", "3"),
					func(*terraform.State) error {
						rendered := fake.snapshot(fakeFleetTargetKey).GetValuesYaml()
						if !strings.Contains(rendered, "replicas: 24") || !strings.Contains(rendered, "feature: true") {
							return fmt.Errorf("removed SET/REMOVE and removed RESET had the wrong effect")
						}
						return nil
					},
				),
			},
		},
	})
}

func TestDeploymentValuesEdits_OwnershipOnlyChange(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	keep := fleetSet("20", "replicas")
	drop := fleetSet("false", "feature")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: editValuesConfig(keep, drop)},
			{
				PreConfig: func() { editFakeFleetOutOfBand(t, fake, fleetReset("feature")) },
				Config:    editValuesConfig(keep),
				Check: resource.ComposeTestCheckFunc(
					checkFleetEditWrite(fake, 2, 3, keep, fleetReset("feature")),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "3"),
				),
			},
			{
				PreConfig: func() { editFakeFleetOutOfBand(t, fake, drop) },
				Config:    editValuesConfig(keep),
				PlanOnly:  true,
			},
		},
	})
}

func TestDeploymentValuesEdits_ImportDriftAndModeSwitch(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	managed := fleetSet("20", "replicas")
	edits := editValuesConfig(managed)
	document := fleetValuesConfig("prod", "", "", fleetYAMLWithReplicas(20))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: edits},
			{ResourceName: fleetValuesAddress, ImportState: true, ImportStateId: "acme/prod:edits", ImportStateVerify: true},
			{Config: edits, Destroy: true},
			{ResourceName: fleetValuesAddress, ImportState: true, ImportStateId: "prod:edits", ImportStatePersist: true},
			{
				PreConfig: func() { editFakeFleetOutOfBand(t, fake, fleetReset("replicas")) },
				Config:    edits,
				Check:     checkFleetEditWrite(fake, 2, 3, managed),
			},
			{
				Config: document,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(fleetValuesAddress, "values_yaml", fleetYAMLWithReplicas(20)),
					resource.TestCheckResourceAttr(fleetValuesAddress, "edit.#", "0"),
					func(*terraform.State) error {
						_, writes := fake.requests()
						if len(writes) != 3 || writes[2].GetDocument() == nil || writes[2].GetExpectedRevision() != 4 {
							return fmt.Errorf("switch to document mode should send one document change")
						}
						return nil
					},
				),
			},
			{
				Config: editValuesConfig(fleetRemove("feature")),
				Check:  checkFleetEditWrite(fake, 4, 4, fleetRemove("feature")),
			},
		},
	})
}

func TestDeploymentValuesEdits_EmptyImport(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	managed := fleetSet("20", "replicas")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:             editValuesConfig(managed),
				ResourceName:       fleetValuesAddress,
				ImportState:        true,
				ImportStateId:      "prod:edits",
				ImportStatePersist: true,
				ImportStateCheck: func(state []*terraform.InstanceState) error {
					if len(state) != 1 || state[0].Attributes["edit.#"] != "0" {
						return fmt.Errorf("empty edits import did not return an empty edit list")
					}
					if _, ok := state[0].Attributes["values_yaml"]; ok {
						return fmt.Errorf("empty edits import populated document values")
					}
					return nil
				},
			},
			{Config: editValuesConfig(managed), Check: checkFleetEditWrite(fake, 1, 1, managed)},
		},
	})
}

func TestDeploymentValuesEdits_RenderFailureRecovery(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	initial := fleetSet("20", "replicas")
	update := fleetSet("24", "replicas")
	renderError := regexp.MustCompile("(?s)Fleet deployment values render failed.*test_template_failure")
	injectFleetRenderFailure(t, fake)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: editValuesConfig(initial), ExpectError: renderError},
			{
				Config: editValuesConfig(initial), PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(fleetValuesAddress, plancheck.ResourceActionCreate),
				}},
			},
			{Config: editValuesConfig(initial), Check: checkFleetEditWrite(fake, 2, 2, initial)},
			{
				PreConfig:   func() { injectFleetRenderFailure(t, fake) },
				Config:      editValuesConfig(update),
				ExpectError: renderError,
			},
			{
				Config: editValuesConfig(update),
				Check: resource.ComposeTestCheckFunc(
					checkFleetEditWrite(fake, 4, 4, update),
					resource.TestCheckResourceAttr(fleetValuesAddress, "revision", "5"),
					resource.TestCheckResourceAttr(fleetValuesAddress, "values_render_state", "SUCCESS"),
				),
			},
		},
	})
}

func TestDeploymentValuesEdits_RPCFailures(t *testing.T) {
	t.Run("stale expected revision", func(t *testing.T) {
		fake, factories := newFleetTestServer(t)
		managed := fleetSet("20", "replicas")
		concurrent := mustFleetDocument(t, fleetYAMLWithReplicas(99))
		fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) {
			target.beforeUpdate = func(target *fakeFleetTarget) { advanceFakeFleetRevision(target, concurrent) }
		})
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: editValuesConfig(managed), ExpectError: regexp.MustCompile("Fleet deployment revision conflict")}},
		})
		if err := checkFleetEditWrite(fake, 1, 1, managed)(nil); err != nil {
			t.Fatal(err)
		}
		if got := fake.snapshot(fakeFleetTargetKey); got.GetRevision() != 2 || got.GetValuesFingerprint() != concurrent.Fingerprint {
			t.Fatal("conflicting edit changed the concurrent revision")
		}
	})

	t.Run("embedded templates", func(t *testing.T) {
		fake, factories := newFleetTestServer(t)
		managed := fleetSet("20", "replicas")
		fake.changeTarget(t, fakeFleetTargetKey, func(target *fakeFleetTarget) { target.embeddedTemplates = true })
		resource.UnitTest(t, resource.TestCase{
			ProtoV6ProviderFactories: factories,
			Steps:                    []resource.TestStep{{Config: editValuesConfig(managed), ExpectError: regexp.MustCompile("Stored templates are required")}},
		})
		if err := checkFleetEditWrite(fake, 1, 1, managed)(nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestDeploymentValuesEdits_Validation(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	one := editValuesConfig(fleetSet("20", "replicas"))
	noValue := editValuesConfig(fleetSet("", "replicas"))
	unexpectedValue := fleetRemove("feature")
	unexpectedValue.ValueYaml = "null"
	for _, test := range []struct {
		name, config, diagnostic string
	}{
		{"both modes", strings.TrimSuffix(one, "}\n") + "  values_yaml = \"feature: true\"\n}\n", "Conflicting deployment values modes"},
		{"view", strings.TrimSuffix(one, "}\n") + "  view = \"FLEET_VALUES\"\n}\n", "View requires document mode"},
		{"operation", strings.Replace(one, "\"SET\"", "\"set\"", 1), "Invalid Fleet edit operation"},
		{"empty path", editValuesConfig(fleetReset()), "Invalid Fleet edit path"},
		{"empty segment", editValuesConfig(fleetReset("")), "Invalid Fleet edit path"},
		{"duplicate", editValuesConfig(fleetSet("20", "replicas"), fleetReset("replicas")), "Duplicate Fleet edit path"},
		{"missing value", noValue, "Invalid Fleet SET value"},
		{"value on remove", editValuesConfig(unexpectedValue), "Unexpected Fleet edit value"},
		{"multiple YAML values", editValuesConfig(fleetSet("true\n---\nfalse", "feature")), "Invalid Fleet SET value"},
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
		t.Fatal("invalid edit configuration reached Fleet")
	}
}

func TestFleetEditYAML(t *testing.T) {
	for _, pair := range [][2]string{
		{"1", "0x1"}, {"1.0", "1e0"}, {"~", "null"}, {"{b: [true], a: null}", "a: ~\nb: [TRUE]"},
		{"{}", "{ }"}, {"[]", "[ ]"},
	} {
		if !equalFleetEditValues(pair[0], pair[1]) {
			t.Errorf("expected equivalent values %q and %q", pair[0], pair[1])
		}
	}
	for _, pair := range [][2]string{{"1", "1.0"}, {"true", "\"true\""}, {"null", "\"null\""}, {"[1,2]", "[2,1]"}} {
		if equalFleetEditValues(pair[0], pair[1]) {
			t.Errorf("expected distinct values %q and %q", pair[0], pair[1])
		}
	}
	for _, raw := range []string{"", "---\nnull\n---\nnull", "&anchor SENTINEL_SECRET", "SENTINEL_SECRET: [", "{SENTINEL_SECRET: 1, SENTINEL_SECRET: 2}"} {
		if _, err := canonicalFleetEditYAML(raw); err == nil || strings.Contains(err.Error(), "SENTINEL_SECRET") {
			t.Errorf("expected a redacted diagnostic, got %v", err)
		}
	}
	for _, raw := range []string{`"first\nsecond\n"`, `{nested: "first\nsecond\n"}`, `["first\nsecond\n\n"]`, "18446744073709551615"} {
		canonical, err := canonicalFleetEditYAML(raw)
		if err != nil || !equalFleetEditValues(raw, canonical) {
			t.Errorf("the wire YAML did not round-trip %q: %q, %v", raw, canonical, err)
		}
	}
}

func TestDeploymentValuesEdits_DeferredValueValidation(t *testing.T) {
	fake, factories := newFleetTestServer(t)
	config := valuesConfigWith(`
  edit {
    op = "SET"
    path = ["replicas"]
    value_yaml = terraform_data.edit.output
  }
`) + `
resource "terraform_data" "edit" {
  input = "SENTINEL_SECRET: ["
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile("Invalid Fleet SET value")},
			{
				Config: strings.Replace(config, "SENTINEL_SECRET: [", "20", 1),
				Check:  checkFleetEditWrite(fake, 1, 1, fleetSet("20", "replicas")),
			},
		},
	})
}

func TestFakeFleetEdits_ParentAndExactReset(t *testing.T) {
	fake, _ := startFakeFleet(t)
	parent := fleetSet("{mode: own}", "settings")
	child := fleetSet("other", "settings", "mode")
	unrelated := fleetSet("true", "external")
	editFakeFleetOutOfBand(t, fake, parent, child, unrelated)
	editFakeFleetOutOfBand(t, fake, fleetReset("settings"))
	got := fake.snapshot(fakeFleetTargetKey).GetUserEdits()
	if !slices.EqualFunc(got, []*fleet.ValuesEdit{unrelated, child}, func(a, b *fleet.ValuesEdit) bool { return proto.Equal(a, b) }) {
		t.Fatal("a parent RESET must retain its descendant edit")
	}
	editFakeFleetOutOfBand(t, fake, fleetRemove("settings"))
	got = fake.snapshot(fakeFleetTargetKey).GetUserEdits()
	if !slices.EqualFunc(got, []*fleet.ValuesEdit{unrelated, fleetRemove("settings")}, func(a, b *fleet.ValuesEdit) bool { return proto.Equal(a, b) }) {
		t.Fatal("a parent REMOVE must replace its descendant edit and retain unrelated edits")
	}
}
