#!/usr/bin/env bash
set -euo pipefail

module="github.com/maryzam/ai-crew-localdev"
failed=0

reject_imports() {
	local packages=$1
	local forbidden=$2
	local label=$3
	local imports
	imports=$(go list -buildvcs=false -f '{{range .Imports}}{{println .}}{{end}}' $packages)
	if printf '%s\n' "$imports" | grep -Eq "$forbidden"; then
		printf 'dependency boundary failed: %s\n' "$label" >&2
		printf '%s\n' "$imports" | grep -E "$forbidden" >&2
		failed=1
	fi
}

allow_internal_imports() {
	local packages=$1
	local allowed=$2
	local label=$3
	local unexpected
	unexpected=$(go list -buildvcs=false -f '{{range .Imports}}{{println .}}{{end}}' $packages | grep -E "^${module}/internal/" | grep -Ev "$allowed" || true)
	if [ -n "$unexpected" ]; then
		printf 'dependency boundary failed: %s\n%s\n' "$label" "$unexpected" >&2
		failed=1
	fi
}

allow_provider_contracts() {
	local packages=$1
	local label=$2
	local unexpected
	unexpected=$(go list -buildvcs=false -f '{{range .Imports}}{{println .}}{{end}}' $packages | grep -E "^${module}/internal/providers/" | grep -Ev "^${module}/internal/providers/([a-z]+/contract|capabilities)$" || true)
	if [ -n "$unexpected" ]; then
		printf 'dependency boundary failed: %s\n%s\n' "$label" "$unexpected" >&2
		failed=1
	fi
}

allow_internal_imports "./internal/modelproxy" "^$" "the greenfield model proxy must not depend on legacy internal packages"
allow_internal_imports "./internal/broker/api" "^${module}/internal/platform/resourceuri$" "broker/api may depend only on the platform resource URI primitive"
allow_internal_imports "./internal/agents/capabilities" "^${module}/internal/platform/modelattrib$" "the agent capability registry may depend only on platform model attribution primitives"
reject_imports "./internal/interception" "^${module}/internal/" "interception profile types must not depend on implementation packages"
allow_internal_imports "./internal/control/plan" "^$" "RunPlan contract must not depend on internal implementation packages"
reject_imports "./internal/control" "(^github.com/spf13/cobra$|^${module}/internal/cli$|^${module}/internal/runtime/|^${module}/internal/broker/(client|core))" "control planner must not depend on CLI, runtime executor, or broker implementation packages"
allow_provider_contracts "./internal/control" "control planner may import provider capabilities and contracts only"
allow_internal_imports "./internal/broker/port ./internal/broker/client" "^${module}/internal/broker/api$" "broker/port and broker/client may depend only on broker/api"
allow_internal_imports "./internal/governance/policycheck" "^${module}/internal/(broker/core|configmodel/(identity|policy)|providers/catalog)$" "governance policy validation adapter may compose only broker core, config models, and provider catalog"
reject_imports "./internal/broker/core" "^${module}/internal/providers/" "broker core must not depend on provider implementations"
reject_imports "./internal/providers/..." "^${module}/internal/broker/core$" "providers must depend on broker ports instead of broker core"
contract_packages=$(go list -buildvcs=false ./internal/providers/... | grep -E '/contract$' || true)
if [ -z "$contract_packages" ]; then
	printf 'dependency boundary failed: no provider contract packages found under internal/providers\n' >&2
	failed=1
else
	allow_internal_imports "$contract_packages" "^${module}/internal/(interception|platform/paths)$" "provider contracts may depend only on interception profile types and the environment contract"
fi
allow_internal_imports "./internal/providers/capabilities" "^${module}/internal/(interception|platform/resourceuri|providers/[a-z]+/contract)$" "the capability registry may depend only on resource URI primitives, interception types, and provider contracts"
allow_provider_contracts "./internal/cli" "CLI may import provider capabilities and contracts only; concrete services belong in an executable composition root"
reject_imports "./internal/cli" "^${module}/internal/runtime/launcher$" "CLI must not import the launcher executor"
allow_provider_contracts "./internal/app/..." "application workflows may import provider capabilities and contracts only"
allow_provider_contracts "./internal/runtime/..." "runtime adapters may import provider capabilities and contracts only, never provider implementations"
reject_imports "./internal/runtime/launcher" "^${module}/internal/providers/" "launcher executor must consume planned provider data, not provider registries or implementations"
allow_internal_imports "./internal/shim/..." "^${module}/internal/(broker/api|broker/client|runtime/session|providers/github/contract|platform/paths)$" "shims may depend only on transport, session authentication, payload contracts, and the environment contract"
reject_imports "./internal/app/... ./internal/runtime/..." "(^github.com/spf13/cobra$|^${module}/internal/cli$)" "application workflows and runtime adapters must not depend on Cobra or CLI packages"
allow_internal_imports "./internal/platform/..." "^${module}/internal/platform/" "platform primitives must not depend on any internal package outside internal/platform"

allow_internal_imports "./internal/evidence" "^${module}/internal/platform/securefile$" "evidence storage may depend only on the secure file primitive"
allow_internal_imports "./internal/runtelemetry" "^${module}/internal/(evidence|platform/boundedqueue)$" "run telemetry may depend only on evidence storage and the bounded queue primitive"
allow_internal_imports "./internal/product/..." "^${module}/internal/product/" "greenfield product packages must not depend on the frozen implementation; extract reviewed mechanisms into internal/product"
allow_internal_imports "./internal/product/telemetry" "^${module}/internal/product/evidence$" "telemetry collection may depend only on evidence storage"
allow_internal_imports "./internal/product/wirecapture" "^${module}/internal/product/(evidence|securefile)$" "wire capture stays isolated: it may depend only on evidence storage and secure files"
allow_internal_imports "./internal/product/runevidence" "^${module}/internal/product/(evidence|paths|phoenix|telemetry|wirecapture)$" "run evidence orchestration may depend only on paths, evidence storage, telemetry, wire capture, and the Phoenix view"
allow_internal_imports "./internal/product/cli" "^${module}/internal/product/(agents|broker|login|project|runevidence|shim|up)$" "CLI presentation must reach storage and capture through application services"
allow_internal_imports "./internal/product/shim" "^${module}/internal/product/telemetry$" "the container shim may depend only on the run socket contract"
allow_internal_imports "./internal/product/github" "^${module}/internal/product/securefile$" "the GitHub App client may depend only on the secure file primitive"
allow_internal_imports "./internal/product/modelproxy" "^${module}/internal/product/securefile$" "the model proxy may depend only on the secure file primitive"
allow_internal_imports "./internal/product/broker" "^${module}/internal/product/(agents|awssts|evidence|gateway|github|login|modelproxy|paths|phoenix|securefile|telemetry|wirecapture)$" "the broker composes custody, evidence, telemetry, capture, the model proxy, GitHub and AWS access, the write gateway, and the Phoenix view"
allow_internal_imports "./internal/product/phoenix" "^${module}/internal/product/(paths|securefile)$" "the Phoenix view may depend only on host paths and the secure file primitive"
allow_internal_imports "./internal/product/gateway" "^${module}/internal/product/(github|securefile)$" "the write gateway may depend only on the GitHub repository contract and the secure file primitive"
allow_internal_imports "./internal/product/awssts" "^$" "the AWS session client depends on no other product package"
allow_internal_imports "./internal/product/up" "^${module}/internal/product/(agents|broker|evidence|login|paths|project|securefile|shim|telemetry)$" "ai up composes the project profile, image, container shim, broker client, and evidence"
allow_internal_imports "./internal/product/project" "^${module}/internal/product/(awssts|github|paths|securefile)$" "the project profile is host-side owner-only configuration that names its GitHub repository and AWS role in the forms their clients accept"
allow_internal_imports "./internal/product/evidence" "^${module}/internal/product/securefile$" "evidence storage may depend only on the secure file primitive"
allow_internal_imports "./cmd/ai" "^${module}/internal/product/" "the greenfield ai command must not depend on the frozen implementation"
exit "$failed"
