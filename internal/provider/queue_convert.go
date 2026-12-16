package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	core "github.com/flyteorg/flyte/v2/gen/go/flyteidl2/core"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	cluster "github.com/unionai/cloud/gen/pb-go/cluster"
	"github.com/unionai/cloud/gen/pb-go/common"
	"github.com/unionai/cloud/gen/pb-go/queue"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// defaultClusterPoolName mirrors clusterpool.DefaultPool in the control plane. This pool is
// created on demand; every other pool must already exist before a queue can reference it.
const defaultClusterPoolName = "default"

// wildcardCluster routes a queue to every enabled and healthy cluster in its pool. When present
// it must be the only entry in the cluster list.
const wildcardCluster = "*"

type queueAcceleratorModel struct {
	DeviceClass   types.String `tfsdk:"device_class"`
	Device        types.String `tfsdk:"device"`
	PartitionSize types.String `tfsdk:"partition_size"`
	Count         types.Int64  `tfsdk:"count"`
}

var queueAcceleratorObjectType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"device_class":   types.StringType,
	"device":         types.StringType,
	"partition_size": types.StringType,
	"count":          types.Int64Type,
}}

// queueNameReservedNote spells out the consequence shared by every destroy path where the queue
// outlives the Terraform resource: the name stays taken, so recreating it needs an import.
const queueNameReservedNote = "Its name remains reserved, so a later apply of the same configuration will fail with an " +
	"\"already exists\" error — use `terraform import` to adopt it again."

const (
	priorityPrefix   = "PRIORITY_"
	fairnessPrefix   = "FAIRNESS_ALGORITHM_"
	statePrefix      = "QUEUE_STATE_"
	schedulingPrefix = "SCHEDULING_ALGORITHM_"
)

// The provider spells enums as lowercase, prefix-stripped strings, matching how roles spell
// their actions.

func queuePriorityFromString(s string) (queue.Priority, bool) {
	v, ok := queue.Priority_value[priorityPrefix+strings.ToUpper(s)]
	if !ok || v == int32(queue.Priority_PRIORITY_UNSPECIFIED) {
		return queue.Priority_PRIORITY_UNSPECIFIED, false
	}
	return queue.Priority(v), true
}

func queueFairnessFromString(s string) (queue.FairnessAlgorithm, bool) {
	v, ok := queue.FairnessAlgorithm_value[fairnessPrefix+strings.ToUpper(s)]
	if !ok || v == int32(queue.FairnessAlgorithm_FAIRNESS_ALGORITHM_UNSPECIFIED) {
		return queue.FairnessAlgorithm_FAIRNESS_ALGORITHM_UNSPECIFIED, false
	}
	return queue.FairnessAlgorithm(v), true
}

func queueSchedulingFromString(s string) (queue.SchedulingAlgorithm, bool) {
	switch s {
	case "default":
		return queue.SchedulingAlgorithm_SCHEDULING_ALGORITHM_UNSPECIFIED, true
	case "strict_fifo":
		return queue.SchedulingAlgorithm_SCHEDULING_ALGORITHM_STRICT_FIFO, true
	case "greedy_capacity":
		return queue.SchedulingAlgorithm_SCHEDULING_ALGORITHM_GREEDY_CAPACITY, true
	default:
		return queue.SchedulingAlgorithm_SCHEDULING_ALGORITHM_UNSPECIFIED, false
	}
}

// enumToTerraform strips the given prefix and lowercases an enum name. Unspecified and
// unrecognized values become null rather than an empty string.
func enumToTerraform(name string, prefix string) types.String {
	if name == "" || name == prefix+"UNSPECIFIED" {
		return types.StringNull()
	}
	return types.StringValue(strings.ToLower(strings.TrimPrefix(name, prefix)))
}

func queuePriorityToTerraform(p queue.Priority) types.String {
	return enumToTerraform(queue.Priority_name[int32(p)], priorityPrefix)
}

func queueFairnessToTerraform(f queue.FairnessAlgorithm) types.String {
	return enumToTerraform(queue.FairnessAlgorithm_name[int32(f)], fairnessPrefix)
}

func queueSchedulingToTerraform(s queue.SchedulingAlgorithm) types.String {
	if s == queue.SchedulingAlgorithm_SCHEDULING_ALGORITHM_UNSPECIFIED {
		return types.StringValue("default")
	}
	return enumToTerraform(queue.SchedulingAlgorithm_name[int32(s)], schedulingPrefix)
}

func queueMaxResourcesToTerraform(ctx context.Context, entries []*core.Resources_ResourceEntry) (types.Map, diag.Diagnostics) {
	resources := make(map[string]string, len(entries))
	for _, entry := range entries {
		var name string
		switch entry.GetName() {
		case core.Resources_CPU:
			name = "cpu"
		case core.Resources_MEMORY:
			name = "memory"
		case core.Resources_EPHEMERAL_STORAGE:
			name = "ephemeral_storage"
		default:
			// Unknown resource names are ignored by the UI as well; GPUs are separately capped.
			continue
		}
		resources[name] = entry.GetValue()
	}
	return types.MapValueFrom(ctx, types.StringType, resources)
}

func queueAcceleratorsFromTerraform(ctx context.Context, value types.List) ([]*cluster.AcceleratorCapacity, diag.Diagnostics) {
	var diags diag.Diagnostics
	if value.IsNull() || value.IsUnknown() {
		return nil, diags
	}
	var models []queueAcceleratorModel
	diags.Append(value.ElementsAs(ctx, &models, false)...)
	if diags.HasError() {
		return nil, diags
	}

	classes := map[string]core.GPUAccelerator_DeviceClass{
		"NVIDIA_GPU":    core.GPUAccelerator_NVIDIA_GPU,
		"GOOGLE_TPU":    core.GPUAccelerator_GOOGLE_TPU,
		"AMAZON_NEURON": core.GPUAccelerator_AMAZON_NEURON,
		"AMD_GPU":       core.GPUAccelerator_AMD_GPU,
		"HABANA_GAUDI":  core.GPUAccelerator_HABANA_GAUDI,
	}
	seen := make(map[string]struct{}, len(models))
	entries := make([]*cluster.AcceleratorCapacity, 0, len(models))
	for i, model := range models {
		className := model.DeviceClass.ValueString()
		if model.DeviceClass.IsNull() || className == "" {
			className = "NVIDIA_GPU"
		}
		deviceClass, ok := classes[className]
		if !ok {
			diags.AddAttributeError(path.Root("max_accelerators").AtListIndex(i).AtName("device_class"), "Invalid accelerator class", fmt.Sprintf("Unknown device class %q. Valid values are NVIDIA_GPU, GOOGLE_TPU, AMAZON_NEURON, AMD_GPU, and HABANA_GAUDI.", className))
			continue
		}
		if model.Count.IsNull() || model.Count.IsUnknown() || model.Count.ValueInt64() <= 0 {
			diags.AddAttributeError(path.Root("max_accelerators").AtListIndex(i).AtName("count"), "Invalid accelerator cap", "count must be a positive integer.")
			continue
		}
		device := ""
		if !model.Device.IsNull() && !model.Device.IsUnknown() {
			device = model.Device.ValueString()
		}
		partitionSize := ""
		if !model.PartitionSize.IsNull() && !model.PartitionSize.IsUnknown() {
			partitionSize = model.PartitionSize.ValueString()
			if partitionSize == "" || strings.TrimSpace(partitionSize) != partitionSize {
				diags.AddAttributeError(path.Root("max_accelerators").AtListIndex(i).AtName("partition_size"), "Invalid partition size", "partition_size must be non-empty and must not have leading or trailing whitespace.")
				continue
			}
		}
		if device == "" && deviceClass != core.GPUAccelerator_NVIDIA_GPU {
			diags.AddAttributeError(path.Root("max_accelerators").AtListIndex(i).AtName("device"), "Device required", "A device model is required for accelerator classes other than NVIDIA_GPU.")
			continue
		}
		selector := fmt.Sprintf("%d/%s/%s", deviceClass, device, partitionSize)
		if _, duplicate := seen[selector]; duplicate {
			diags.AddAttributeError(path.Root("max_accelerators").AtListIndex(i), "Duplicate accelerator cap", "Each device class, device, and partition size combination may appear only once.")
			continue
		}
		seen[selector] = struct{}{}

		accelerator := &core.GPUAccelerator{Device: device, DeviceClass: deviceClass}
		if partitionSize == "" {
			accelerator.PartitionSizeValue = &core.GPUAccelerator_Unpartitioned{Unpartitioned: true}
		} else {
			accelerator.PartitionSizeValue = &core.GPUAccelerator_PartitionSize{PartitionSize: partitionSize}
		}
		entries = append(entries, &cluster.AcceleratorCapacity{Accelerator: accelerator, Count: model.Count.ValueInt64()})
	}
	return entries, diags
}

func queueAcceleratorsToTerraform(ctx context.Context, entries []*cluster.AcceleratorCapacity) (types.List, diag.Diagnostics) {
	models := make([]queueAcceleratorModel, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || entry.GetAccelerator() == nil {
			continue
		}
		acc := entry.GetAccelerator()
		className := core.GPUAccelerator_DeviceClass_name[int32(acc.GetDeviceClass())]
		if className == "" {
			className = fmt.Sprintf("UNKNOWN_%d", acc.GetDeviceClass())
		}
		model := queueAcceleratorModel{
			DeviceClass:   types.StringValue(className),
			Device:        types.StringNull(),
			PartitionSize: types.StringNull(),
			Count:         types.Int64Value(entry.GetCount()),
		}
		if acc.GetDevice() != "" {
			model.Device = types.StringValue(acc.GetDevice())
		}
		if acc.GetPartitionSize() != "" {
			model.PartitionSize = types.StringValue(acc.GetPartitionSize())
		}
		models = append(models, model)
	}
	return types.ListValueFrom(ctx, queueAcceleratorObjectType, models)
}

func queueStateToTerraform(s queue.QueueState) types.String {
	return enumToTerraform(queue.QueueState_name[int32(s)], statePrefix)
}

func timestampToTerraform(ts *timestamppb.Timestamp) types.String {
	if ts == nil {
		return types.StringNull()
	}
	return types.StringValue(ts.AsTime().UTC().Format(time.RFC3339))
}

// queueCountToUint32 converts one of the concurrency/depth knobs, all of which are uint32 on
// the wire and use 0 to mean unlimited.
func queueCountToUint32(value types.Int64, attribute string) (uint32, diag.Diagnostics) {
	var diags diag.Diagnostics
	number, problem := int64ToUint32(attribute, value, 0)
	if problem != "" {
		diags.AddAttributeError(path.Root(attribute), "Value out of range", problem)
	}
	return number, diags
}

// buildQueueSpec assembles the complete spec from the plan. UpdateQueue replaces the spec
// wholesale rather than merging, so create and update both send every field.
func buildQueueSpec(ctx context.Context, data *QueueResourceModel) (*queue.QueueSpec, diag.Diagnostics) {
	var diags diag.Diagnostics

	runConcurrency, d := queueCountToUint32(data.RunConcurrency, "run_concurrency")
	diags.Append(d...)
	actionConcurrency, d := queueCountToUint32(data.ActionConcurrency, "action_concurrency")
	diags.Append(d...)
	depth, d := queueCountToUint32(data.Depth, "depth")
	diags.Append(d...)

	priority, ok := queuePriorityFromString(data.Priority.ValueString())
	if !ok {
		diags.AddAttributeError(
			path.Root("priority"),
			"Invalid priority",
			fmt.Sprintf("Unknown queue priority %q. Valid values are: min, medium, max.", data.Priority.ValueString()),
		)
	}

	fairness, ok := queueFairnessFromString(data.Fairness.ValueString())
	if !ok {
		diags.AddAttributeError(
			path.Root("fairness"),
			"Invalid fairness algorithm",
			fmt.Sprintf("Unknown queue fairness algorithm %q. Valid values are: round_robin, shuffle_interleave.", data.Fairness.ValueString()),
		)
	}

	scheduling, ok := queueSchedulingFromString(data.Scheduling.ValueString())
	if !ok {
		diags.AddAttributeError(
			path.Root("scheduling"),
			"Invalid scheduling policy",
			fmt.Sprintf("Unknown queue scheduling policy %q. Valid values are: default, strict_fifo, greedy_capacity.", data.Scheduling.ValueString()),
		)
	}

	var clusters []string
	if !data.Clusters.IsNull() && !data.Clusters.IsUnknown() {
		diags.Append(data.Clusters.ElementsAs(ctx, &clusters, false)...)
	}
	for _, c := range clusters {
		if c == wildcardCluster && len(clusters) != 1 {
			diags.AddAttributeError(
				path.Root("clusters"),
				"Invalid cluster list",
				fmt.Sprintf("When %q is used it must be the only entry in clusters, got %d entries.", wildcardCluster, len(clusters)),
			)
			break
		}
	}

	var maxResources map[string]string
	if !data.MaxResources.IsNull() && !data.MaxResources.IsUnknown() {
		diags.Append(data.MaxResources.ElementsAs(ctx, &maxResources, false)...)
	}
	maxAccelerators, acceleratorDiags := queueAcceleratorsFromTerraform(ctx, data.MaxAccelerators)
	diags.Append(acceleratorDiags...)
	resourceNames := map[string]core.Resources_ResourceName{
		"cpu":               core.Resources_CPU,
		"memory":            core.Resources_MEMORY,
		"ephemeral_storage": core.Resources_EPHEMERAL_STORAGE,
	}
	resourceEntries := make([]*core.Resources_ResourceEntry, 0, len(maxResources))
	for name, value := range maxResources {
		resourceName, valid := resourceNames[name]
		if !valid {
			diags.AddAttributeError(
				path.Root("max_resources"),
				"Invalid resource cap name",
				fmt.Sprintf("Unknown max_resources key %q. Valid keys are: cpu, memory, ephemeral_storage.", name),
			)
			continue
		}
		if value == "" || strings.TrimSpace(value) != value {
			diags.AddAttributeError(
				path.Root("max_resources").AtMapKey(name),
				"Invalid resource quantity",
				fmt.Sprintf("max_resources[%q] must not be blank or have leading or trailing whitespace. Provide a Kubernetes quantity such as %q.", name, "16"),
			)
			continue
		}
		resourceEntries = append(resourceEntries, &core.Resources_ResourceEntry{
			Name:  resourceName,
			Value: value,
		})
	}

	if diags.HasError() {
		return nil, diags
	}

	return &queue.QueueSpec{
		RunConcurrency:    runConcurrency,
		ActionConcurrency: actionConcurrency,
		Depth:             depth,
		Priority:          priority,
		Fairness:          fairness,
		Scheduling:        scheduling,
		MaxResources:      resourceEntries,
		MaxAccelerators:   maxAccelerators,
		Clusters:          clusters,
		ClusterPoolName:   data.ClusterPoolName.ValueString(),
	}, diags
}

// applyQueueToModel copies a server-returned queue back over the model, so that computed
// attributes and any server-side normalization land in state.
func applyQueueToModel(data *QueueResourceModel, q *queue.Queue) diag.Diagnostics {
	var diags diag.Diagnostics

	if q == nil {
		diags.AddError("Client Error", "The control plane returned an empty queue.")
		return diags
	}

	data.Id = types.StringValue(q.GetId().GetName())
	data.Name = types.StringValue(q.GetId().GetName())

	spec := q.GetSpec()
	data.ClusterPoolName = types.StringValue(spec.GetClusterPoolName())
	data.Clusters = convertStringsToSet(spec.GetClusters())
	data.RunConcurrency = types.Int64Value(int64(spec.GetRunConcurrency()))
	data.ActionConcurrency = types.Int64Value(int64(spec.GetActionConcurrency()))
	data.Depth = types.Int64Value(int64(spec.GetDepth()))
	data.Priority = queuePriorityToTerraform(spec.GetPriority())
	data.Fairness = queueFairnessToTerraform(spec.GetFairness())
	data.Scheduling = queueSchedulingToTerraform(spec.GetScheduling())
	maxResources := make(map[string]string, len(spec.GetMaxResources()))
	for _, entry := range spec.GetMaxResources() {
		var name string
		switch entry.GetName() {
		case core.Resources_CPU:
			name = "cpu"
		case core.Resources_MEMORY:
			name = "memory"
		case core.Resources_EPHEMERAL_STORAGE:
			name = "ephemeral_storage"
		default:
			// Unknown fields are ignored by the UI as well; GPUs are separately capped.
			continue
		}
		maxResources[name] = entry.GetValue()
	}
	var mapDiags diag.Diagnostics
	data.MaxResources, mapDiags = types.MapValueFrom(context.Background(), types.StringType, maxResources)
	diags.Append(mapDiags...)
	data.MaxAccelerators, mapDiags = queueAcceleratorsToTerraform(context.Background(), spec.GetMaxAccelerators())
	diags.Append(mapDiags...)
	if data.Drain.IsNull() || data.Drain.IsUnknown() {
		data.Drain = types.BoolValue(false)
	}

	data.State = queueStateToTerraform(q.GetStatus().GetState())
	data.ClusterManaged = types.BoolValue(q.GetStatus().GetClusterManaged())
	data.AvailableClusters = convertArrayToSetGetter(
		q.GetStatus().GetAvailableClusters(),
		func(c *common.ClusterIdentifier) string { return c.GetName() },
	)

	data.CreatedAt = timestampToTerraform(q.GetCreatedAt())
	data.UpdatedAt = timestampToTerraform(q.GetUpdatedAt())
	data.DeletedAt = timestampToTerraform(q.GetDeletedAt())

	return diags
}
