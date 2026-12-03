package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/flyteorg/flyte/v2/gen/go/flyteidl2/settings"
)

// fakeSettingsService mimics the parts of SettingsService the resource relies on:
// one record per scope, a version that must match on update, and UpdateSettings
// replacing the stored record whole. The embedded interface covers the RPCs the
// resource never calls.
type fakeSettingsService struct {
	settings.SettingsServiceClient
	org     string
	records map[string]*settings.SettingsRecord

	creates, updates int
	// beforeUpdate runs once ahead of the next UpdateSettings, to simulate
	// another writer changing the scope between the read and the write.
	beforeUpdate func()
	// conflictCode is the status UpdateSettings returns for a stale version.
	// Union's control plane uses Aborted, the default here; open-source Flyte
	// uses FailedPrecondition.
	conflictCode codes.Code
}

func newFakeSettingsService(org string) *fakeSettingsService {
	return &fakeSettingsService{org: org, records: map[string]*settings.SettingsRecord{}}
}

func scopeID(key *settings.SettingsKey) string {
	return key.GetDomain() + "/" + key.GetProject()
}

// seed stores a record at a scope as if it had been written by another client.
func (f *fakeSettingsService) seed(domain, project string, s *settings.Settings) {
	key := &settings.SettingsKey{Org: f.org, Domain: domain, Project: project}
	f.records[scopeID(key)] = &settings.SettingsRecord{Key: key, Settings: s, Version: 1}
}

func (f *fakeSettingsService) stored(domain, project string) *settings.Settings {
	rec := f.records[scopeID(&settings.SettingsKey{Domain: domain, Project: project})]
	return rec.GetSettings()
}

func (f *fakeSettingsService) GetSettingsForEdit(ctx context.Context, in *settings.GetSettingsForEditRequest, opts ...grpc.CallOption) (*settings.GetSettingsForEditResponse, error) {
	// Like the service, stamp the caller's org and return one record per level,
	// with an empty record at version 0 where nothing is stored.
	levels := []*settings.SettingsKey{{Org: f.org}}
	if d := in.GetKey().GetDomain(); d != "" {
		levels = append(levels, &settings.SettingsKey{Org: f.org, Domain: d})
		if p := in.GetKey().GetProject(); p != "" {
			levels = append(levels, &settings.SettingsKey{Org: f.org, Domain: d, Project: p})
		}
	}
	resp := &settings.GetSettingsForEditResponse{RequestedKey: levels[len(levels)-1]}
	for _, key := range levels {
		if rec, ok := f.records[scopeID(key)]; ok {
			resp.Levels = append(resp.Levels, proto.Clone(rec).(*settings.SettingsRecord))
			continue
		}
		resp.Levels = append(resp.Levels, &settings.SettingsRecord{Key: key, Settings: &settings.Settings{}})
	}
	return resp, nil
}

func (f *fakeSettingsService) CreateSettings(ctx context.Context, in *settings.CreateSettingsRequest, opts ...grpc.CallOption) (*settings.CreateSettingsResponse, error) {
	f.creates++
	id := scopeID(in.GetKey())
	if _, ok := f.records[id]; ok {
		return nil, status.Error(codes.AlreadyExists, "settings already exist")
	}
	f.records[id] = &settings.SettingsRecord{
		Key:      &settings.SettingsKey{Org: f.org, Domain: in.GetKey().GetDomain(), Project: in.GetKey().GetProject()},
		Settings: proto.Clone(in.GetSettings()).(*settings.Settings),
		Version:  1,
	}
	return &settings.CreateSettingsResponse{}, nil
}

func (f *fakeSettingsService) UpdateSettings(ctx context.Context, in *settings.UpdateSettingsRequest, opts ...grpc.CallOption) (*settings.UpdateSettingsResponse, error) {
	f.updates++
	if hook := f.beforeUpdate; hook != nil {
		f.beforeUpdate = nil
		hook()
	}
	rec, ok := f.records[scopeID(in.GetKey())]
	if !ok {
		return nil, status.Error(codes.NotFound, "settings not found")
	}
	if rec.GetVersion() != in.GetVersion() {
		code := f.conflictCode
		if code == codes.OK {
			code = codes.Aborted
		}
		return nil, status.Error(code, "version conflict")
	}
	rec.Settings = proto.Clone(in.GetSettings()).(*settings.Settings)
	rec.Version++
	return &settings.UpdateSettingsResponse{}, nil
}

func stringSetting(v string) *settings.StringSetting {
	return &settings.StringSetting{State: settings.SettingState_SETTING_STATE_VALUE, StringValue: v}
}

// unmanagedSettings is a record holding only settings the resource does not
// model, plus one field the vendored proto does not know about at all.
func unmanagedSettings() *settings.Settings {
	s := &settings.Settings{
		Run: &settings.RunSettings{
			MaxActionConcurrency: &settings.Int64Setting{State: settings.SettingState_SETTING_STATE_VALUE, IntValue: 20},
		},
		TaskResource: &settings.TaskResourceSettings{
			Min: &settings.TaskResourceDefaults{
				Cpu: &settings.QuantitySetting{State: settings.SettingState_SETTING_STATE_VALUE, QuantityValue: "500m"},
			},
		},
		EnvironmentVariables: &settings.StringMapSetting{
			State:    settings.SettingState_SETTING_STATE_VALUE,
			MapValue: &settings.StringMap{Entries: map[string]string{"TEAM": "ml"}},
		},
	}
	// Field 10 of Settings exists on the server but not in the vendored proto.
	unknown := protowire.AppendTag(nil, 10, protowire.BytesType)
	unknown = protowire.AppendBytes(unknown, []byte("newer-setting"))
	s.ProtoReflect().SetUnknown(unknown)
	return s
}

func assertUnmanagedIntact(t *testing.T, got *settings.Settings) {
	t.Helper()
	if v := got.GetRun().GetMaxActionConcurrency().GetIntValue(); v != 20 {
		t.Errorf("run.max_action_concurrency was not preserved, got %d", v)
	}
	if v := got.GetTaskResource().GetMin().GetCpu().GetQuantityValue(); v != "500m" {
		t.Errorf("task_resource.min.cpu was not preserved, got %q", v)
	}
	if v := got.GetEnvironmentVariables().GetMapValue().GetEntries()["TEAM"]; v != "ml" {
		t.Errorf("environment_variables was not preserved, got %q", v)
	}
	if !strings.Contains(string(got.ProtoReflect().GetUnknown()), "newer-setting") {
		t.Error("a setting unknown to the vendored proto was dropped")
	}
}

func settingsOverrideSchema(t *testing.T) resource.SchemaResponse {
	t.Helper()
	resp := resource.SchemaResponse{}
	NewSettingsOverrideResource().Schema(context.Background(), resource.SchemaRequest{}, &resp)
	return resp
}

// settingsOverrideValues is one resource instance; an empty string is a null attribute.
type settingsOverrideValues struct {
	org, domain, project                                  string
	defaultQueue, runBaseDir, rawDataPath, serviceAccount string
}

func settingsOverrideRaw(v settingsOverrideValues) tftypes.Value {
	attrs := map[string]string{
		"id": "", "scope": "",
		"org": v.org, "domain": v.domain, "project": v.project,
		"default_queue": v.defaultQueue, "run_base_dir": v.runBaseDir,
		"raw_data_path": v.rawDataPath, "service_account": v.serviceAccount,
	}
	types := map[string]tftypes.Type{}
	values := map[string]tftypes.Value{}
	for name, val := range attrs {
		types[name] = tftypes.String
		if val == "" {
			values[name] = tftypes.NewValue(tftypes.String, nil)
		} else {
			values[name] = tftypes.NewValue(tftypes.String, val)
		}
	}
	return tftypes.NewValue(tftypes.Object{AttributeTypes: types}, values)
}

func settingsOverridePlan(t *testing.T, v settingsOverrideValues) tfsdk.Plan {
	t.Helper()
	return tfsdk.Plan{Schema: settingsOverrideSchema(t).Schema, Raw: settingsOverrideRaw(v)}
}

func settingsOverrideState(t *testing.T, v settingsOverrideValues) tfsdk.State {
	t.Helper()
	return tfsdk.State{Schema: settingsOverrideSchema(t).Schema, Raw: settingsOverrideRaw(v)}
}

func newSettingsOverrideResource(svc *fakeSettingsService, allowedOrgs ...string) *SettingsOverrideResource {
	return &SettingsOverrideResource{conn: svc, ctx: &providerContext{org: "acme", allowedOrgs: allowedOrgs}}
}

func TestSettingsOverrideResource_CreateNewScope(t *testing.T) {
	svc := newFakeSettingsService("acme")
	r := newSettingsOverrideResource(svc)

	resp := &resource.CreateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Create(context.Background(), resource.CreateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{domain: "development", project: "flytesnacks", defaultQueue: "batch"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create() errors: %v", resp.Diagnostics.Errors())
	}

	if svc.creates != 1 || svc.updates != 0 {
		t.Errorf("expected one CreateSettings and no UpdateSettings, got %d and %d", svc.creates, svc.updates)
	}
	got := svc.stored("development", "flytesnacks")
	if q := got.GetRun().GetDefaultQueue(); q.GetState() != settings.SettingState_SETTING_STATE_VALUE || q.GetStringValue() != "batch" {
		t.Errorf("unexpected default_queue: %v", q)
	}
	if got.GetRun().GetRunBaseDir() != nil || got.GetStorage().GetRawDataPath() != nil || got.GetSecurity().GetServiceAccount() != nil {
		t.Errorf("unset attributes should not be written: %v", got)
	}

	var state SettingsOverrideResourceModel
	resp.State.Get(context.Background(), &state)
	if state.Id.ValueString() != "acme/development/flytesnacks" || state.Scope.ValueString() != "PROJECT" || state.Org.ValueString() != "acme" {
		t.Errorf("unexpected computed attributes: id=%s scope=%s org=%s", state.Id, state.Scope, state.Org)
	}
}

// The service replaces the whole record on update, so a write must carry every
// setting already stored at the scope, not just the ones this resource models.
func TestSettingsOverrideResource_CreatePreservesUnmanagedSettings(t *testing.T) {
	svc := newFakeSettingsService("acme")
	svc.seed("development", "", unmanagedSettings())
	r := newSettingsOverrideResource(svc)

	resp := &resource.CreateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Create(context.Background(), resource.CreateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{domain: "development", defaultQueue: "batch"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create() errors: %v", resp.Diagnostics.Errors())
	}

	if svc.creates != 0 || svc.updates != 1 {
		t.Errorf("expected an UpdateSettings on the existing record, got creates=%d updates=%d", svc.creates, svc.updates)
	}
	got := svc.stored("development", "")
	if got.GetRun().GetDefaultQueue().GetStringValue() != "batch" {
		t.Errorf("default_queue was not written: %v", got.GetRun())
	}
	assertUnmanagedIntact(t, got)
}

func TestSettingsOverrideResource_UpdateClearsRemovedAttribute(t *testing.T) {
	svc := newFakeSettingsService("acme")
	existing := unmanagedSettings()
	existing.Run.DefaultQueue = stringSetting("batch")
	existing.Storage = &settings.StorageSettings{RawDataPath: stringSetting("gs://bucket/raw")}
	svc.seed("", "", existing)
	r := newSettingsOverrideResource(svc)

	// raw_data_path is dropped from the configuration; default_queue changes.
	resp := &resource.UpdateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{org: "acme", defaultQueue: "gpu"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update() errors: %v", resp.Diagnostics.Errors())
	}

	got := svc.stored("", "")
	if got.GetRun().GetDefaultQueue().GetStringValue() != "gpu" {
		t.Errorf("default_queue was not updated: %v", got.GetRun())
	}
	if got.GetStorage().GetRawDataPath() != nil {
		t.Errorf("raw_data_path should be cleared so it inherits, got %v", got.GetStorage().GetRawDataPath())
	}
	assertUnmanagedIntact(t, got)
}

func TestSettingsOverrideResource_UpdateRetriesVersionConflict(t *testing.T) {
	for name, code := range map[string]codes.Code{
		"union control plane": codes.Aborted,
		"open-source flyte":   codes.FailedPrecondition,
	} {
		t.Run(name, func(t *testing.T) { testUpdateRetriesVersionConflict(t, code) })
	}
}

func testUpdateRetriesVersionConflict(t *testing.T, conflictCode codes.Code) {
	svc := newFakeSettingsService("acme")
	svc.conflictCode = conflictCode
	svc.seed("", "", &settings.Settings{})
	// Another client writes labels between this resource's read and its write.
	svc.beforeUpdate = func() {
		rec := svc.records[scopeID(&settings.SettingsKey{})]
		rec.Settings.Labels = &settings.StringMapSetting{
			State:    settings.SettingState_SETTING_STATE_VALUE,
			MapValue: &settings.StringMap{Entries: map[string]string{"owner": "platform"}},
		}
		rec.Version++
	}
	r := newSettingsOverrideResource(svc)

	resp := &resource.UpdateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{org: "acme", defaultQueue: "batch"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update() errors: %v", resp.Diagnostics.Errors())
	}

	if svc.updates != 2 {
		t.Errorf("expected the write to be retried once, got %d UpdateSettings calls", svc.updates)
	}
	got := svc.stored("", "")
	if got.GetRun().GetDefaultQueue().GetStringValue() != "batch" {
		t.Errorf("default_queue was not written: %v", got.GetRun())
	}
	if got.GetLabels().GetMapValue().GetEntries()["owner"] != "platform" {
		t.Error("the concurrent writer's labels were overwritten")
	}
}

func TestSettingsOverrideResource_Read(t *testing.T) {
	svc := newFakeSettingsService("acme")
	// The org record holds a default queue too; it must not leak into the domain scope's state.
	svc.seed("", "", &settings.Settings{Run: &settings.RunSettings{DefaultQueue: stringSetting("org-queue")}})
	domain := unmanagedSettings()
	domain.Security = &settings.SecuritySettings{ServiceAccount: stringSetting("runner")}
	svc.seed("development", "", domain)
	r := newSettingsOverrideResource(svc)

	resp := &resource.ReadResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Read(context.Background(), resource.ReadRequest{
		State: settingsOverrideState(t, settingsOverrideValues{org: "acme", domain: "development", defaultQueue: "stale"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read() errors: %v", resp.Diagnostics.Errors())
	}

	var state SettingsOverrideResourceModel
	resp.State.Get(context.Background(), &state)
	if !state.DefaultQueue.IsNull() {
		t.Errorf("default_queue is not set at this scope, got %s", state.DefaultQueue)
	}
	if state.ServiceAccount.ValueString() != "runner" {
		t.Errorf("expected service_account 'runner', got %s", state.ServiceAccount)
	}
	if state.Scope.ValueString() != "DOMAIN" {
		t.Errorf("expected scope DOMAIN, got %s", state.Scope)
	}
}

func TestSettingsOverrideResource_ReadRemovesMissingRecord(t *testing.T) {
	r := newSettingsOverrideResource(newFakeSettingsService("acme"))

	resp := &resource.ReadResponse{State: settingsOverrideState(t, settingsOverrideValues{org: "acme", defaultQueue: "batch"})}
	r.Read(context.Background(), resource.ReadRequest{
		State: settingsOverrideState(t, settingsOverrideValues{org: "acme", defaultQueue: "batch"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read() errors: %v", resp.Diagnostics.Errors())
	}
	if !resp.State.Raw.IsNull() {
		t.Error("expected the resource to be removed from state when no record is stored")
	}
}

func TestSettingsOverrideResource_DeleteClearsOnlyManagedSettings(t *testing.T) {
	svc := newFakeSettingsService("acme")
	existing := unmanagedSettings()
	existing.Run.DefaultQueue = stringSetting("batch")
	existing.Run.RunBaseDir = stringSetting("gs://bucket/meta")
	svc.seed("development", "flytesnacks", existing)
	r := newSettingsOverrideResource(svc)

	resp := &resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{
		State: settingsOverrideState(t, settingsOverrideValues{org: "acme", domain: "development", project: "flytesnacks", defaultQueue: "batch"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete() errors: %v", resp.Diagnostics.Errors())
	}

	got := svc.stored("development", "flytesnacks")
	if got.GetRun().GetDefaultQueue() != nil || got.GetRun().GetRunBaseDir() != nil {
		t.Errorf("managed settings should be cleared, got %v", got.GetRun())
	}
	assertUnmanagedIntact(t, got)
}

func TestSettingsOverrideResource_DeleteWithNothingToClear(t *testing.T) {
	svc := newFakeSettingsService("acme")
	svc.seed("", "", unmanagedSettings())
	r := newSettingsOverrideResource(svc)

	resp := &resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{
		State: settingsOverrideState(t, settingsOverrideValues{org: "acme"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete() errors: %v", resp.Diagnostics.Errors())
	}
	if svc.creates != 0 || svc.updates != 0 {
		t.Errorf("expected no writes, got creates=%d updates=%d", svc.creates, svc.updates)
	}
}

// An explicit UNSET stops inheritance just as a value does, so destroy has to
// clear it even though Read reports the attribute as null.
func TestSettingsOverrideResource_DeleteClearsUnset(t *testing.T) {
	svc := newFakeSettingsService("acme")
	stored := unmanagedSettings()
	stored.Run.DefaultQueue = &settings.StringSetting{State: settings.SettingState_SETTING_STATE_UNSET}
	svc.seed("", "", stored)
	r := newSettingsOverrideResource(svc)

	resp := &resource.DeleteResponse{}
	r.Delete(context.Background(), resource.DeleteRequest{
		State: settingsOverrideState(t, settingsOverrideValues{org: "acme"}),
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete() errors: %v", resp.Diagnostics.Errors())
	}

	got := svc.stored("", "")
	if overridden(got.GetRun().GetDefaultQueue()) {
		t.Errorf("default_queue is still overridden after destroy: %v", got.GetRun().GetDefaultQueue())
	}
	assertUnmanagedIntact(t, got)
}

func TestSettingsOverrideResource_OrgNotAllowed(t *testing.T) {
	svc := newFakeSettingsService("acme")
	r := newSettingsOverrideResource(svc, "acme")

	resp := &resource.CreateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Create(context.Background(), resource.CreateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{org: "other", defaultQueue: "batch"}),
	}, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("expected an error for an org outside allowed_orgs")
	}
	if svc.creates != 0 || svc.updates != 0 {
		t.Error("nothing should be written for a disallowed org")
	}
}

// The service acts on the caller's org whatever the key says, so a mismatch has
// to fail instead of writing to an organization the configuration did not name.
func TestSettingsOverrideResource_OrgMismatchFails(t *testing.T) {
	svc := newFakeSettingsService("acme")
	r := newSettingsOverrideResource(svc)

	resp := &resource.CreateResponse{State: tfsdk.State{Schema: settingsOverrideSchema(t).Schema}}
	r.Create(context.Background(), resource.CreateRequest{
		Plan: settingsOverridePlan(t, settingsOverrideValues{org: "other", defaultQueue: "batch"}),
	}, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("expected an error when the service resolves a different org")
	}
	if svc.creates != 0 || svc.updates != 0 {
		t.Error("nothing should be written when the org does not match")
	}
}

func TestSettingsOverrideResource_ValidateProjectRequiresDomain(t *testing.T) {
	r := &SettingsOverrideResource{}
	schema := settingsOverrideSchema(t).Schema

	resp := &resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: schema, Raw: settingsOverrideRaw(settingsOverrideValues{project: "flytesnacks"})},
	}, resp)
	if !resp.Diagnostics.HasError() {
		t.Error("expected an error for a project without a domain")
	}

	resp = &resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: schema, Raw: settingsOverrideRaw(settingsOverrideValues{domain: "development", project: "flytesnacks"})},
	}, resp)
	if resp.Diagnostics.HasError() {
		t.Errorf("unexpected errors: %v", resp.Diagnostics.Errors())
	}
}

func TestSettingsOverrideResource_ImportState(t *testing.T) {
	r := &SettingsOverrideResource{}

	resp := &resource.ImportStateResponse{State: settingsOverrideState(t, settingsOverrideValues{})}
	r.ImportState(context.Background(), resource.ImportStateRequest{ID: "acme/development/flytesnacks"}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("ImportState() errors: %v", resp.Diagnostics.Errors())
	}
	var state SettingsOverrideResourceModel
	resp.State.Get(context.Background(), &state)
	if state.Org.ValueString() != "acme" || state.Domain.ValueString() != "development" || state.Project.ValueString() != "flytesnacks" {
		t.Errorf("unexpected imported keys: org=%s domain=%s project=%s", state.Org, state.Domain, state.Project)
	}

	// Too many parts, or an empty part that would resolve to a broader scope than intended.
	for _, id := range []string{"a/b/c/d", "", "/", "acme/", "acme/development/", "acme//research", "/development/research"} {
		resp = &resource.ImportStateResponse{State: settingsOverrideState(t, settingsOverrideValues{})}
		r.ImportState(context.Background(), resource.ImportStateRequest{ID: id}, resp)
		if !resp.Diagnostics.HasError() {
			t.Errorf("expected an error for import ID %q", id)
		}
	}
}
