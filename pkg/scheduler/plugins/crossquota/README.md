# Resource Quota Plugin (crossquota)

The Resource Quota Plugin (`crossquota`) is a Volcano scheduler plugin that limits resource usage of non-GPU tasks on GPU nodes. This plugin is a more general version of the CPU Quota Plugin, supporting multiple resource types including CPU, memory, ephemeral storage, hugepages, and other custom resources.

## Overview

The plugin automatically identifies GPU nodes and non-GPU tasks, then enforces resource quotas to ensure fair resource allocation. It supports both global configuration and node-specific overrides through annotations.

## Features

- **GPU Node Detection**: Automatically identifies GPU nodes based on configurable resource patterns
- **Non-GPU Task Identification**: Distinguishes non-GPU tasks from GPU tasks based on resource requests
- **Multi-Resource Support**: Supports quotas for CPU, memory, ephemeral storage, hugepages, and custom resources
- **Flexible Quota Configuration**: Supports both absolute resource quotas and percentage-based quotas
- **Node-Specific Overrides**: Allows per-node quota configuration through annotations
- **Real-time Tracking**: Monitors resource usage on GPU nodes in real-time
- **Regex Support**: Supports regular expressions for GPU resource name patterns
- **Backward Compatibility**: Defaults to CPU-only quotas for backward compatibility
- **Node Ordering Support**: Scores and ranks nodes based on resource utilization with configurable strategies
- **Label Selector Support**: Allows filtering pods based on labels using Kubernetes standard LabelSelector format

## Configuration

### Plugin Arguments

The plugin accepts the following configuration arguments:

#### Basic Configuration

- `gpu-resource-names`: Comma-separated list of GPU resource names (supports regex)
- `quota-resources`: Comma-separated list of resource names to be quota-controlled
- `quota.<resource-name>`: Absolute quota for a specific resource (e.g., `quota.cpu: "4"`)
- `quota-percentage.<resource-name>`: Percentage quota for a specific resource (e.g., `quota-percentage.memory: "50"`)
- `label-selector`: Label selector for filtering pods (structured format with matchLabels and matchExpressions)

#### Node Ordering Configuration

- `crossQuotaWeight`: Plugin weight for node ordering (default: 10)
- `weight.<resource-name>`: Weight for specific resource in scoring calculation (e.g., `weight.cpu: 10`, `weight.memory: 1`)

### Node Annotations

Nodes can override the global configuration using annotations:

- `volcano.sh/crossquota-<resource-name>`: Node-specific absolute quota for a resource
- `volcano.sh/crossquota-percentage-<resource-name>`: Node-specific percentage quota for a resource

### Pod Annotations

Pods can specify their preferred scoring strategy using annotations:

- `volcano.sh/crossquota-scoring-strategy`: Scoring strategy for node selection
  - `most-allocated`: Prioritize nodes with higher resource utilization (resource concentration)
  - `least-allocated`: Prioritize nodes with lower resource utilization (resource distribution)
  - Default: `most-allocated`

### Label Selector Configuration

The `label-selector` argument allows you to filter which pods are controlled by the crossquota plugin. It supports the standard Kubernetes LabelSelector format with both `matchLabels` and `matchExpressions`.

#### Supported Operators in matchExpressions

- `In`: Label value must be in the specified list
- `NotIn`: Label value must not be in the specified list
- `Exists`: Label key must exist (value doesn't matter)
- `DoesNotExist`: Label key must not exist

#### Label Selector Behavior

- If no label selector is configured, the plugin applies to all non-GPU pods on GPU nodes (default behavior)
- If a label selector is configured, only pods matching the selector are controlled by the plugin
- Pods that don't match the label selector are ignored by both predicate and scoring functions
- When calculating current resource usage on nodes, only matching pods are counted

### Priority Order

1. Node annotation `volcano.sh/crossquota-<resource-name>` (highest priority)
2. Node annotation `volcano.sh/crossquota-percentage-<resource-name>`
3. Plugin argument `quota.<resource-name>`
4. Plugin argument `quota-percentage.<resource-name>`
5. Full allocatable resource (no quota)

**Note**: If both quota and percentage are specified for the same resource at the same level, quota takes precedence.

## Usage

### 1. Enable Plugin in Scheduler Configuration

```yaml
kind: ConfigMap
apiVersion: v1
metadata:
  name: volcano-scheduler-configmap
  namespace: volcano-system
data:
  volcano-scheduler.conf: |
    actions: "enqueue, allocate, backfill"
    tiers:
    - plugins:
      - name: priority
      - name: gang
      - name: conformance
    - plugins:
      - name: drf
      - name: predicates
      - name: crossquota
        arguments:
          gpu-resource-names: "nvidia.com/gpu,amd.com/gpu"
          quota-resources: "cpu,memory,ephemeral-storage"
          quota.cpu: "4"
          quota.memory: "8Gi"
          quota-percentage.ephemeral-storage: "50"
          # Node ordering configuration
          crossQuotaWeight: 10
          weight.cpu: 10
          weight.memory: 1
          # Optional: Label selector to filter pods
          label-selector:
            matchLabels:
              quota-controlled: "true"
            matchExpressions:
              - key: environment
                operator: In
                values:
                  - production
                  - staging
      - name: nodeorder
      - name: binpack
```

### 2. Node-Specific Configuration

```yaml
apiVersion: v1
kind: Node
metadata:
  name: gpu-node-1
  annotations:
    volcano.sh/crossquota-cpu: "6"
    volcano.sh/crossquota-memory: "12Gi"
    volcano.sh/crossquota-percentage-ephemeral-storage: "75"
spec:
  # ... node specification
```

## Examples

### Example 1: Basic Multi-Resource Configuration

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu"
quota-resources: "cpu,memory,ephemeral-storage"
quota.cpu: "4"
quota.memory: "8Gi"
quota.ephemeral-storage: "10Gi"
```

This configuration:
- Identifies nodes with `nvidia.com/gpu` resources as GPU nodes
- Limits non-GPU tasks to use maximum 4 CPU cores, 8Gi memory, and 10Gi ephemeral storage on GPU nodes
- Allows GPU tasks to use full resources

### Example 2: Percentage-Based Quotas

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu,amd.com/gpu"
quota-resources: "cpu,memory,ephemeral-storage"
quota-percentage.cpu: "50"
quota-percentage.memory: "75"
quota-percentage.ephemeral-storage: "60"
```

This configuration:
- Identifies nodes with `nvidia.com/gpu` or `amd.com/gpu` resources as GPU nodes
- Limits non-GPU tasks to use maximum 50% CPU, 75% memory, and 60% ephemeral storage on GPU nodes

### Example 3: Mixed Configuration

```yaml
# Scheduler configuration
gpu-resource-names: ".*\\.com/gpu"
quota-resources: "cpu,memory,ephemeral-storage"
quota.cpu: "2"
quota.memory: "4Gi"
quota-percentage.ephemeral-storage: "50"
```

This configuration:
- Identifies nodes with any resource ending in `.com/gpu` as GPU nodes
- Limits non-GPU tasks to use maximum 2 CPU cores and 4Gi memory (absolute quotas)
- Limits non-GPU tasks to use maximum 50% ephemeral storage (percentage quota)

### Example 4: Custom Resources

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu"
quota-resources: "cpu,memory,hugepages-1Gi"
quota.cpu: "4"
quota.memory: "8Gi"
quota.hugepages-1Gi: "2Gi"
```

This configuration:
- Supports custom resources beyond the standard Kubernetes resources
- Limits non-GPU tasks to use maximum 2 hugepages of 1Gi each (hugepages are measured in bytes, so the quota value must be a byte quantity such as "2Gi")

### Example 5: Backward Compatibility (CPU Only)

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu"
# No quota-resources specified - defaults to CPU only
quota.cpu: "4"
```

This configuration:
- Maintains backward compatibility with CPU-only configurations
- Defaults to controlling only CPU resources when `quota-resources` is not specified

### Example 6: Label Selector with matchLabels

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu"
quota-resources: "cpu,memory"
quota.cpu: "8"
quota.memory: "16Gi"
label-selector:
  matchLabels:
    quota-controlled: "true"
    environment: "production"
```

This configuration:
- Only applies quota control to pods that have both labels: `quota-controlled=true` AND `environment=production`
- Other non-GPU pods without these labels can use unlimited resources on GPU nodes
- Useful for selectively applying quotas to specific workload types

### Example 7: Label Selector with matchExpressions

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu"
quota-resources: "cpu,memory"
quota-percentage.cpu: "50"
quota-percentage.memory: "75"
label-selector:
  matchExpressions:
    - key: kubernetes.io/os
      operator: In
      values:
        - linux
    - key: workload-type
      operator: NotIn
      values:
        - system
        - critical
    - key: quota-enabled
      operator: Exists
```

This configuration:
- Applies to pods where:
  - OS is Linux
  - Workload type is NOT system or critical
  - The label `quota-enabled` exists (regardless of value)
- Provides fine-grained control over which pods are quota-controlled

### Example 8: Combined matchLabels and matchExpressions

```yaml
# Scheduler configuration
gpu-resource-names: "nvidia.com/gpu,amd.com/gpu"
quota-resources: "cpu,memory,ephemeral-storage"
quota.cpu: "16"
quota.memory: "32Gi"
quota-percentage.ephemeral-storage: "50"
label-selector:
  matchLabels:
    team: "data-science"
  matchExpressions:
    - key: environment
      operator: In
      values:
        - development
        - testing
        - staging
    - key: priority
      operator: NotIn
      values:
        - high
        - critical
```

This configuration:
- Applies to data science team pods in development/testing/staging environments
- Excludes high and critical priority pods from quota control
- Allows flexible policy enforcement based on multiple criteria

## Resource Format Support

### Standard Resources

- **CPU**: Supports cores (e.g., "4") or millicores (e.g., "4000m")
- **Memory**: Supports various units (e.g., "8Gi", "8192Mi", "8G")
- **Ephemeral Storage**: Supports various units (e.g., "10Gi", "10240Mi")

### Custom Resources

- **Hugepages**: Supports hugepage resources; quota values are measured in bytes (e.g., `quota.hugepages-1Gi: "2Gi"` for 2 pages of 1Gi each)
- **Other Custom Resources**: Supports any custom resource defined in the cluster

### Percentage Values

- Must be between 0 and 100
- 0 means the resource is completely banned for non-GPU pods on GPU nodes
- Applied to the node's allocatable resource amount
- Example: `quota-percentage.cpu: "50"` means 50% of the node's allocatable CPU

## Node Ordering

The plugin supports node ordering functionality to optimize node selection based on resource utilization patterns.

### Scoring Strategies

#### Most-Allocated Strategy (Default)

Prioritizes nodes with higher resource utilization (resource concentration).

**Formula**: `score = (used + requested) / total × resourceWeight`

**Use Cases**:
- Consolidate workloads on fewer nodes
- Preserve complete nodes for large tasks
- Optimize for resource packing

**Example**:
```yaml
apiVersion: v1
kind: Pod
metadata:
  name: cpu-pod-1
  annotations:
    volcano.sh/crossquota-scoring-strategy: "most-allocated"
spec:
  containers:
  - name: app
    resources:
      requests:
        cpu: "2"
        memory: "4Gi"
```

#### Least-Allocated Strategy

Prioritizes nodes with lower resource utilization (resource distribution).

**Formula**: `score = (total - used - requested) / total × resourceWeight`

**Use Cases**:
- Distribute workloads evenly across nodes
- Avoid resource hotspots
- Balance resource usage

**Example**:
```yaml
apiVersion: v1
kind: Pod
metadata:
  name: cpu-pod-2
  annotations:
    volcano.sh/crossquota-scoring-strategy: "least-allocated"
spec:
  containers:
  - name: app
    resources:
      requests:
        cpu: "2"
        memory: "4Gi"
```

### Score Calculation

The final score for a node is calculated as:

1. **Resource Score**: Calculate score for each resource based on strategy
2. **Weighted Score**: Apply resource weights to each resource score
3. **Normalized Score**: Divide by total weight to normalize
4. **Final Score**: Multiply by plugin weight

```
finalScore = (Σ(resourceScore × resourceWeight) / Σ(resourceWeight)) × pluginWeight
```

### Configuration Example

```yaml
- name: crossquota
  arguments:
    # Basic quota configuration
    gpu-resource-names: "nvidia.com/gpu"
    quota-resources: "cpu,memory"
    quota.cpu: "32"
    quota-percentage.memory: "50"
    
    # Node ordering configuration
    crossQuotaWeight: 10      # Plugin weight
    weight.cpu: 10            # CPU weight (higher = more important)
    weight.memory: 1          # Memory weight (lower = less important)
```

### Behavior

- **Scope**: Only applies to non-GPU tasks on GPU nodes
- **Default Strategy**: `most-allocated` if not specified
- **Weight Defaults**: CPU=10, Memory=1
- **Plugin Weight Default**: 10
- **Zero Weight**: If `crossQuotaWeight` is 0, node ordering is disabled

## How It Works

1. **Session Initialization**: During `OnSessionOpen`, the plugin:
   - Parses and validates the label selector configuration
   - Identifies GPU nodes based on configured resource patterns
   - Calculates resource quotas for each GPU node
   - Creates tracking structures for resource usage
   - Registers predicate function for quota enforcement
   - Registers node ordering function for scoring (if weight > 0)

2. **Predicate Function**: During scheduling, the plugin:
   - Skips non-GPU tasks and non-GPU nodes
   - Checks if the task matches the label selector (if configured)
   - Skips tasks that don't match the label selector
   - Calculates current resource usage from matching tasks already on the node
   - Checks if adding the task would exceed any resource quota
   - Returns error if any quota would be exceeded

3. **Node Ordering Function**: During scheduling, the plugin:
   - Scores only non-GPU tasks on GPU nodes
   - Checks if the task matches the label selector (if configured)
   - Returns zero score for tasks that don't match the label selector
   - Reads scoring strategy from Pod annotation
   - Calculates current resource usage from matching tasks on the node
   - Computes weighted score based on strategy and resource weights
   - Returns final score for node ranking

4. **Session Cleanup**: During `OnSessionClose`, the plugin:
   - Clears all tracking data
   - Prepares for the next scheduling session

## Error Handling

The plugin handles various error conditions:

- **Invalid GPU Patterns**: Invalid regex patterns are logged and ignored
- **Invalid Quota Values**: Invalid quota values result in errors during quota calculation
- **Invalid Percentage Values**: Percentages outside the 0-100 range are rejected; a percentage of 0 is valid and completely bans the resource for non-GPU pods
- **Missing Configuration**: If no quota is configured for a resource, full allocatable amount is used
- **Resource Tracking**: Ensures accurate resource tracking even with task failures

## Monitoring

The plugin provides detailed logging:

- Plugin initialization and weight configuration (level 3)
- Label selector parsing and validation (level 4)
- GPU node identification (level 4)
- Resource quota calculations (level 4)
- Node ordering scores (level 4)
- Resource weight parsing (level 4)
- Detailed resource scoring breakdown (level 5)

Example log messages:
```
crossquota initialized. GPUPatterns=[nvidia.com/gpu], quotaResources=[cpu memory], labelSelector=quota-controlled=true
crossquota: parsed label selector: quota-controlled=true,environment in (production,staging)
crossquota: plugin weight=10, resource weights=map[cpu:10 memory:1]
crossquota: node gpu-node-1 quota cpu set to 4000 (original 8000)
crossquota: parsed resource weight cpu = 10
Crossquota score for Task default/cpu-pod-1 on node gpu-node-1 is: 75.5
Task default/cpu-pod-1 on node gpu-node-1 resource cpu, strategy: most-allocated, weight: 10, need 2000.000000, used 2000.000000, total 4000.000000, score 1.000000
```

## Best Practices

### General Configuration

1. **Configure GPU Resource Names**: Ensure GPU resource names are correctly specified
2. **Set Appropriate Quotas**: Balance between non-GPU task needs and GPU task requirements
3. **Use Node Annotations**: Override global settings for specific nodes when needed
4. **Monitor Usage**: Regularly check resource usage patterns to optimize quota settings
5. **Test Configuration**: Validate configuration in a test environment before production
6. **Resource Units**: Use consistent and appropriate units for different resource types
7. **Backward Compatibility**: Start with CPU-only configuration and gradually add other resources

### Node Ordering Configuration

1. **Choose Appropriate Strategy**: 
   - Use `most-allocated` for workload consolidation and resource packing
   - Use `least-allocated` for workload distribution and load balancing

2. **Set Resource Weights**:
   - Assign higher weights to more critical resources
   - Example: `weight.cpu: 10, weight.memory: 1` prioritizes CPU over memory
   - Adjust weights based on your workload characteristics

3. **Tune Plugin Weight**:
   - Default weight is 10, suitable for most scenarios
   - Increase weight to give crossquota more influence in scheduling
   - Set to 0 to disable node ordering while keeping predicate function

4. **Use Pod Annotations Strategically**:
   - Apply different strategies for different workload types
   - Batch jobs may prefer `most-allocated` for better packing
   - Long-running services may prefer `least-allocated` for stability

5. **Monitor Scoring Results**:
   - Enable V(4) logging to see score calculations
   - Enable V(5) logging for detailed resource-level scoring
   - Adjust weights based on observed scheduling patterns

