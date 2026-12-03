#!/bin/bash

#
# Copyright 2021 The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#

export VK_ROOT=$( cd "$( dirname "${BASH_SOURCE[0]}" )" && pwd )/..
export VC_BIN=${VK_ROOT}/${BIN_DIR}/${BIN_OSARCH}
export TAG=${TAG:-$(git -C "${VK_ROOT}" rev-parse --verify HEAD 2>/dev/null || echo "latest")}
export IMAGE_PREFIX=${IMAGE_PREFIX:-volcanosh}
export LOG_LEVEL=3
export CLEANUP_CLUSTER=${CLEANUP_CLUSTER:-1}
export E2E_TYPE=${E2E_TYPE:-"ALL"}
export ARTIFACTS_PATH=${ARTIFACTS_PATH:-"${VK_ROOT}/volcano-e2e-logs"}
export NAMESPACE_QUEUE_ENABLE=${NAMESPACE_QUEUE_ENABLE:-false}
if [[ "${E2E_TYPE}" == "ALL" || "${E2E_TYPE}" == "NAMESPACEQUEUE" ]]; then
  export NAMESPACE_QUEUE_ENABLE=true
fi
if [[ "${E2E_TYPE}" == "ALL" || "${E2E_TYPE}" == "NAMESPACEQUEUE" ]]; then
  export SCHEDULER_CONFIG_FILE=${SCHEDULER_CONFIG_FILE:-config/volcano-scheduler-namespacequeue.conf}
elif [[ "${E2E_TYPE}" == "DEVICETOPOLOGY" ]]; then
  export SCHEDULER_CONFIG_FILE=${SCHEDULER_CONFIG_FILE:-config/volcano-scheduler-device-topology-ci.conf}
else
  export SCHEDULER_CONFIG_FILE=${SCHEDULER_CONFIG_FILE:-config/volcano-scheduler-ci.conf}
fi
export KWOK_CHART_VERSION=${KWOK_CHART_VERSION:-0.3.0}
export KWOK_IMAGE_REPOSITORY=${KWOK_IMAGE_REPOSITORY:-registry.k8s.io/kwok/kwok}
export KWOK_IMAGE_TAG=${KWOK_IMAGE_TAG:-v0.8.0}
if [[ "${HYPERNODE_E2E_PROFILE:-full}" == "ownership-transition" ]]; then
  # Keep this profile focused on controller ownership handover. The full
  # profiles cover admission-enabled deployments, while each Helm upgrade
  # restarts admission and can transiently reject an unrelated reconciliation.
  export VOLCANO_ADMISSION_ENABLE=false
fi
DRA_GINKGO_FOCUS=${DRA_GINKGO_FOCUS:-"DRA (Quota )?E2E Test"}
mkdir -p "$ARTIFACTS_PATH"

NAMESPACE=${NAMESPACE:-volcano-system}
CLUSTER_NAME=${CLUSTER_NAME:-integration}

export CLUSTER_CONTEXT=("--name" "${CLUSTER_NAME}")

export KIND_OPT=${KIND_OPT:="--config ${VK_ROOT}/hack/e2e-kind-config.yaml"}

# kwok node config
export KWOK_NODE_CPU=${KWOK_NODE_CPU:-8}      # 8 cores
export KWOK_NODE_MEMORY=${KWOK_NODE_MEMORY:-8Gi}  # 8GB

# create kwok node
function create-kwok-node() {
  local node_index=$1

  kubectl apply -f - <<EOF
apiVersion: v1
kind: Node
metadata:
  annotations:
    node.alpha.kubernetes.io/ttl: "0"
    kwok.x-k8s.io/node: fake
  labels:
    beta.kubernetes.io/arch: amd64
    beta.kubernetes.io/os: linux
    kubernetes.io/arch: amd64
    kubernetes.io/hostname: kwok-node-${node_index}
    kubernetes.io/os: linux
    kubernetes.io/role: agent
    node-role.kubernetes.io/agent: ""
    type: kwok
  name: kwok-node-${node_index}
spec:
  taints:
  - effect: NoSchedule
    key: kwok.x-k8s.io/node
    value: fake
status:
  capacity:
    cpu: "${KWOK_NODE_CPU}"
    memory: "${KWOK_NODE_MEMORY}"
    pods: "110"
  allocatable:
    cpu: "${KWOK_NODE_CPU}"
    memory: "${KWOK_NODE_MEMORY}"
    pods: "110"
EOF
}

# install kwok nodes
function install-kwok-nodes() {
  local node_count=$1
  for i in $(seq 0 $((node_count-1))); do
    create-kwok-node $i
  done
}

function install-volcano {
  install-helm

  # judge crd version
  major=$(kubectl version --output yaml | awk '/serverVersion/,0' |grep -E 'major:' | awk '{print $2}' | tr "\"" " ")
  minor=$(kubectl version --output yaml | awk '/serverVersion/,0' |grep -E 'minor:' | awk '{print $2}' | tr "\"" " ")
  crd_version="v1"
  # if k8s version less than v1.18, crd version use v1beta
  if [ "$major" -le "1" ]; then
    if [ "$minor" -lt "18" ]; then
      crd_version="v1beta1"
    fi
  fi

  echo "Ensure create namespace"
  kubectl apply -f installer/namespace.yaml

case ${E2E_TYPE} in
"ADMISSION_POLICY")
  echo "Install volcano chart with crd version $crd_version and VAP/MAP enabled"
  cat <<EOF | helm install ${CLUSTER_NAME} installer/helm/chart/volcano \
  --namespace ${NAMESPACE} \
  --kubeconfig ${KUBECONFIG} \
  --values - \
  --wait
basic:
  image_pull_policy: IfNotPresent
  image_tag_version: ${TAG}
  scheduler_config_file: config/volcano-scheduler-ci.conf
  crd_version: ${crd_version}

custom:
  scheduler_log_level: 5
  admission_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  controller_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  scheduler_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  default_ns:
    node-role.kubernetes.io/control-plane: ""
  scheduler_feature_gates: ${FEATURE_GATES}
  scheduler_unschedulable_job_cache_debug_metrics: ${UNSCHEDULABLE_JOB_CACHE_DEBUG_METRICS:-false}
  admission_feature_gates: ${FEATURE_GATES}
  enabled_admissions: ""
  vap_enable: true
  map_enable: true
EOF
  ;;
"ADMISSION_WEBHOOK")
  echo "Install volcano chart with crd version $crd_version and all webhook"
  cat <<EOF | helm install ${CLUSTER_NAME} installer/helm/chart/volcano \
  --namespace ${NAMESPACE} \
  --kubeconfig ${KUBECONFIG} \
  --values - \
  --wait
basic:
  image_pull_policy: IfNotPresent
  image_tag_version: ${TAG}
  scheduler_config_file: config/volcano-scheduler-ci.conf
  crd_version: ${crd_version}

custom:
  scheduler_log_level: 5
  admission_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  controller_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  scheduler_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  default_ns:
    node-role.kubernetes.io/control-plane: ""
  scheduler_feature_gates: ${FEATURE_GATES}
  scheduler_unschedulable_job_cache_debug_metrics: ${UNSCHEDULABLE_JOB_CACHE_DEBUG_METRICS:-false}
  admission_feature_gates: ${FEATURE_GATES}
  enabled_admissions: "/pods/mutate,/queues/mutate,/podgroups/mutate,/jobs/mutate,/jobs/validate,/jobflows/validate,/pods/validate,/queues/validate,/podgroups/validate,/hypernodes/validate,/cronjobs/validate"
  vap_enable: false
  map_enable: false
EOF
  ;;
"AGENTSCHEDULER"|"AGENTSCHEDULER_NONE"|"AGENTSCHEDULER_SOFT"|"AGENTSCHEDULER_HARD")
  agent_scheduler_sharding_mode="${E2E_TYPE#AGENTSCHEDULER_}"
  if [[ "${agent_scheduler_sharding_mode}" == "AGENTSCHEDULER" ]]; then
    agent_scheduler_sharding_mode="NONE"
  fi
  agent_scheduler_sharding_mode=$(echo "${agent_scheduler_sharding_mode}" | tr '[:upper:]' '[:lower:]')
  echo "Install volcano chart with crd version $crd_version, sharding controller and agent scheduler ${agent_scheduler_sharding_mode} mode enabled"
  helm-install-volcano "  controller_log_level: 5
  controller_enabled_controllers: \"*\"
  agent_scheduler_enable: true
  agent_scheduler_sharding_mode: ${agent_scheduler_sharding_mode}
  agent_scheduler_worker_count: 2
  agent_scheduler_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  sharding_configmap_data: |
    schedulerConfigs:
      - name: agent-scheduler
        type: agent
        policies:
          - name: allocation-rate
            weight: 1
            arguments:
              minCPUUtil: 0.0
              maxCPUUtil: 0.6
          - name: node-limit
            arguments:
              minNodes: 1
              maxNodes: 1
      - name: volcano
        type: volcano
        policies:
          - name: node-limit
            arguments:
              minNodes: 1
              maxNodes: 100
    shardSyncPeriod: "30s"
    enableNodeEventTrigger: true"
  ;;
"SHARDINGCONTROLLER")
  echo "Install volcano chart with crd version $crd_version and sharding controller enabled"
  helm-install-volcano '  controller_log_level: 5
  controller_enabled_controllers: "*"
  sharding_configmap_data: |
    schedulerConfigs:
      - name: volcano
        type: volcano
        policies:
          - name: allocation-rate
            weight: 1
            arguments:
              minCPUUtil: 0.0
              maxCPUUtil: 0.6
          - name: node-limit
            arguments:
              minNodes: 2
              maxNodes: 100
      - name: agent-scheduler
        type: agent
        policies:
          - name: allocation-rate
            weight: 1
            arguments:
              minCPUUtil: 0.7
              maxCPUUtil: 1.0
          - name: warmup
            weight: 1
          - name: node-limit
            arguments:
              minNodes: 2
              maxNodes: 100
    shardSyncPeriod: "60s"
    enableNodeEventTrigger: true'
  ;;
"SCHEDULERSHARDING"|"SCHEDULERSHARDING_NONE"|"SCHEDULERSHARDING_SOFT"|"SCHEDULERSHARDING_HARD")
  scheduler_sharding_mode="${E2E_TYPE#SCHEDULERSHARDING_}"
  if [[ "${scheduler_sharding_mode}" == "SCHEDULERSHARDING" ]]; then
    scheduler_sharding_mode="HARD"
  fi
  scheduler_sharding_mode=$(echo "${scheduler_sharding_mode}" | tr '[:upper:]' '[:lower:]')
  echo "Install volcano chart with crd version $crd_version and scheduler sharding ${scheduler_sharding_mode} mode enabled"
  helm-install-volcano "  controller_log_level: 5
  controller_enabled_controllers: \"*\"
  scheduler_sharding_mode: ${scheduler_sharding_mode}
  sharding_configmap_data: |
    schedulerConfigs:
      - name: volcano
        type: volcano
        policies:
          - name: allocation-rate
            weight: 1
            arguments:
              minCPUUtil: 0.0
              maxCPUUtil: 0.6
          - name: node-limit
            arguments:
              minNodes: 1
              maxNodes: 1
      - name: agent-scheduler
        type: agent
        policies:
          - name: node-limit
            arguments:
              minNodes: 1
              maxNodes: 100
    shardSyncPeriod: "30s"
    enableNodeEventTrigger: true"
  ;;
"HYPERNODE")
  hypernode_controller_replicas=1
  if [[ "${HYPERNODE_CONTROLLER_MODE:-controller-manager}" == "standalone" ]]; then
    # Exercise leader election and failover for the independently published image.
    hypernode_controller_replicas=2
  fi
  echo "Install volcano chart for HyperNode ${HYPERNODE_CONTROLLER_MODE:-controller-manager} E2E"
  helm-install-volcano "  hypernode_controller_replicas: ${hypernode_controller_replicas}
  controller_config_override:
    networkTopologyDiscovery:
      - source: label
        enabled: true
        config:
          networkTopologyTypes:
            e2e-rack-topology:
              - nodeLabel: volcano.sh/e2e-hypernode-rack
              - nodeLabel: kubernetes.io/hostname"
  ;;
*)
  echo "Install volcano chart with crd version $crd_version"
  helm-install-volcano
  ;;
esac
}

# helm-install-volcano installs volcano with common helm values.
# Pass case-specific custom values as a string argument (optional).
# The extra values are written to a temporary file and merged via --values
# so that YAML literal block scalars (|) are parsed correctly.
function helm-install-volcano {
  local extra_custom_values="${1:-}"
  local extra_values_flag=""
  if [[ -n "${extra_custom_values}" ]]; then
    local tmpfile
    tmpfile=$(mktemp /tmp/volcano-extra-values-XXXXXX.yaml)
    cat > "${tmpfile}" <<EXTRA
custom:
${extra_custom_values}
EXTRA
    extra_values_flag="--values ${tmpfile}"
  fi
  cat <<EOF | helm install ${CLUSTER_NAME} installer/helm/chart/volcano \
  --namespace ${NAMESPACE} \
  --kubeconfig ${KUBECONFIG} \
  --values - \
  ${extra_values_flag} \
  --wait
basic:
  image_pull_policy: IfNotPresent
  image_tag_version: ${TAG}
  scheduler_config_file: ${SCHEDULER_CONFIG_FILE}
  crd_version: ${crd_version}

custom:
  scheduler_log_level: 5
  hypernode_controller_mode: ${HYPERNODE_CONTROLLER_MODE:-controller-manager}
  controller_enable: ${VOLCANO_CONTROLLER_ENABLE:-true}
  scheduler_enable: ${VOLCANO_SCHEDULER_ENABLE:-true}
  admission_enable: ${VOLCANO_ADMISSION_ENABLE:-true}
  hypernode_controller_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  admission_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  controller_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  scheduler_tolerations:
    - key: "node-role.kubernetes.io/control-plane"
      operator: "Exists"
      effect: "NoSchedule"
    - key: "node-role.kubernetes.io/master"
      operator: "Exists"
      effect: "NoSchedule"
  default_ns:
    node-role.kubernetes.io/control-plane: ""
  scheduler_feature_gates: ${FEATURE_GATES}
  scheduler_unschedulable_job_cache_debug_metrics: ${UNSCHEDULABLE_JOB_CACHE_DEBUG_METRICS:-false}
  admission_feature_gates: ${FEATURE_GATES}
  namespace_queue_enable: ${NAMESPACE_QUEUE_ENABLE}
  enabled_admissions: "/pods/mutate,/queues/mutate,/podgroups/mutate,/jobs/mutate,/jobs/validate,/jobflows/validate,/pods/validate,/queues/validate,/podgroups/validate,/hypernodes/validate,/cronjobs/validate"
EOF
  local helm_status=${PIPESTATUS[1]}
  [[ -n "${extra_values_flag}" ]] && rm -f "${tmpfile}"
  return "${helm_status}"
}

function uninstall-volcano {
  helm uninstall "${CLUSTER_NAME}" -n ${NAMESPACE}
}

function generate-log {
    echo "Generating volcano log files"
    kind export logs "${CLUSTER_CONTEXT[@]}" "$ARTIFACTS_PATH"
}

# clean up
function cleanup {
  uninstall-volcano

  echo "Running kind: [kind delete cluster ${CLUSTER_CONTEXT[*]}]"
  kind delete cluster "${CLUSTER_CONTEXT[@]}"
}

echo $* | grep -E -q "\-\-help|\-h"
if [[ $? -eq 0 ]]; then
  echo "Customize the kind-cluster name:

    export CLUSTER_NAME=<custom cluster name>  # default: integration

Customize kind options other than --name:

    export KIND_OPT=<kind options>

Disable displaying volcano component logs:

    export SHOW_VOLCANO_LOGS=0

Skip cluster creation and Volcano installation (use existing cluster):

    export SKIP_CLUSTER_SETUP=1
"
  exit 0
fi

source "${VK_ROOT}/hack/lib/install.sh"

if [[ -z ${KUBECONFIG+x} ]]; then
    export KUBECONFIG="${HOME}/.kube/config"
fi

if [[ "${SKIP_CLUSTER_SETUP:-0}" -eq 1 ]]; then
    echo "Skipping cluster setup (SKIP_CLUSTER_SETUP=1), using existing cluster"
    check-prerequisites
else
    if [[ $CLEANUP_CLUSTER -eq 1 ]]; then
        trap cleanup EXIT
    fi

    check-prerequisites
    kind-up-cluster
    install-kwok-with-helm
    install-volcano
fi

# Run e2e test
cd ${VK_ROOT}

install-ginkgo-if-not-exist

case ${E2E_TYPE} in
"ALL")
    echo "Running e2e..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --nodes=4 --compilers=4 --randomize-all --randomize-suites --fail-on-pending --cover --trace --race --slow-spec-threshold='30s' --progress ./test/e2e/jobp/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/jobseq/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/schedulingbase/
    # k8s 1.37 init will import its e2e suite, these k8s's suites need to skip
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --skip="\[sig-.*\]" --slow-spec-threshold='30s' --progress ./test/e2e/schedulingaction/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/vcctl/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/cronjob/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress --focus="${DRA_GINKGO_FOCUS}" ./test/e2e/dra/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/admission/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/namespacequeue/
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -r --slow-spec-threshold='30s' --progress ./test/e2e/hypernode/
    ;;
"JOBP")
    echo "Running parallel job e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --nodes=4 --compilers=4 --randomize-all --randomize-suites --fail-on-pending --cover --trace --race --slow-spec-threshold='30s' --progress ./test/e2e/jobp/
    ;;
"JOBSEQ")
    echo "Running sequence job e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/jobseq/
    ;;
"SCHEDULINGBASE")
    echo "Running scheduling base e2e suite...(need skip k8s framework's suites)"
    # k8s 1.37 init will import its e2e suite, these k8s's suites need to skip
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --skip="\[sig-.*\]" --slow-spec-threshold='30s' --progress ./test/e2e/schedulingbase/
    ;;
"SCHEDULINGACTION")
    echo "Running scheduling action e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/schedulingaction/
    ;;
"SCHEDULINGGATES")
    echo "Running scheduling gates e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/schedulinggates/
    ;;
"UNSCHEDULABLEJOBCACHE")
  echo "Running unschedulable job cache e2e suite..."
  KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/unschedulablejobcache/
  ;;
"VCCTL")
    echo "Running vcctl e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/vcctl/
    ;;
"STRESS")
    echo "Running stress e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/stress/
    ;;
"DRA")
    echo "Running dra e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress --focus="${DRA_GINKGO_FOCUS}" ./test/e2e/dra/
    ;;
"CSI")
    echo "Running csi e2e suite..."
    KUBECONFIG=${KUBECONFIG} ./hack/install-csi-hostpath.sh
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/csi/
    ;;
"ADMISSION_POLICY")
    echo "Running admission policy e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/admission/
    ;;
"ADMISSION_WEBHOOK")
    echo "Running admission webhook e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/admission/
    ;;
"NAMESPACEQUEUE")
    echo "Running NamespaceQueue e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} NAMESPACE=${NAMESPACE} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/namespacequeue/
    ;;
"HYPERNODE")
    echo "Creating 8 kwok nodes for 3-tier topology"
    install-kwok-nodes 8
    echo "Running hypernode e2e suite..."
    hypernode_ginkgo_args=()
    if [[ "${HYPERNODE_E2E_PROFILE:-full}" == "ownership-transition" ]]; then
      hypernode_ginkgo_args+=(--focus="HyperNode controller ownership transition")
    elif [[ "${HYPERNODE_E2E_PROFILE:-full}" == "podgroup-anti-affinity" ]]; then
      hypernode_ginkgo_args+=(--label-filter="podgroup-anti-affinity")
    elif [[ "${HYPERNODE_E2E_PROFILE:-full}" == "podgroup-anti-affinity-normal" ]]; then
      hypernode_ginkgo_args+=(--label-filter="podgroup-anti-affinity && normal-path")
    elif [[ "${HYPERNODE_E2E_PROFILE:-full}" == "podgroup-anti-affinity-network-topology" ]]; then
      hypernode_ginkgo_args+=(--label-filter="podgroup-anti-affinity && network-topology-combination")
    fi
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} VOLCANO_E2E_RELEASE_NAME=${CLUSTER_NAME} VOLCANO_E2E_NAMESPACE=${NAMESPACE} VOLCANO_E2E_CHART_PATH=${VK_ROOT}/installer/helm/chart/volcano ginkgo -r --slow-spec-threshold='30s' --progress "${hypernode_ginkgo_args[@]}" ./test/e2e/hypernode/
    ;;
"CRONJOB")
    echo "Running cronjob e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/cronjob/
    ;;
"AGENTSCHEDULER"|"AGENTSCHEDULER_NONE"|"AGENTSCHEDULER_SOFT"|"AGENTSCHEDULER_HARD")
    agent_scheduler_sharding_mode="${E2E_TYPE#AGENTSCHEDULER_}"
    if [[ "${agent_scheduler_sharding_mode}" == "AGENTSCHEDULER" ]]; then
      agent_scheduler_sharding_mode="NONE"
    fi
    agent_scheduler_sharding_mode=$(echo "${agent_scheduler_sharding_mode}" | tr '[:upper:]' '[:lower:]')
    echo "Running agent scheduler ${agent_scheduler_sharding_mode} e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo --label-filter="${agent_scheduler_sharding_mode}" -v -r --slow-spec-threshold='30s' --progress ./test/e2e/agentscheduler/
    ;;
"SHARDINGCONTROLLER")
    echo "Running sharding controller e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/shardingcontroller/
    ;;
"DEVICETOPOLOGY")
    echo "Creating 2 kwok nodes for device topology tests"
    install-kwok-nodes 2
    echo "Running device topology e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} VOLCANO_E2E_NAMESPACE=${NAMESPACE} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/devicetopology/
    ;;
"GANGEVICT")
    echo "Creating 4 kwok nodes for gang eviction topology tests"
    install-kwok-nodes 4
    echo "Running gang eviction e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo -v -r --slow-spec-threshold='30s' --progress ./test/e2e/gangevict/
    ;;
"SCHEDULERSHARDING"|"SCHEDULERSHARDING_NONE"|"SCHEDULERSHARDING_SOFT"|"SCHEDULERSHARDING_HARD")
    scheduler_sharding_mode="${E2E_TYPE#SCHEDULERSHARDING_}"
    if [[ "${scheduler_sharding_mode}" == "SCHEDULERSHARDING" ]]; then
      scheduler_sharding_mode="HARD"
    fi
    scheduler_sharding_mode=$(echo "${scheduler_sharding_mode}" | tr '[:upper:]' '[:lower:]')
    echo "Running scheduler sharding ${scheduler_sharding_mode} e2e suite..."
    KUBECONFIG=${KUBECONFIG} GOOS=${OS} ginkgo --label-filter="${scheduler_sharding_mode}" -v -r --slow-spec-threshold='30s' --progress ./test/e2e/schedulersharding/
    ;;
esac

if [[ $? -ne 0 ]]; then
  generate-log
  exit 1
fi
