#!/usr/bin/env bash
set -euo pipefail

module="github.com/maryzam/ai-crew-localdev"
failed=0

allow_internal_imports() {
	local packages=$1
	local allowed=$2
	local label=$3
	local imports unexpected
	imports=$(go list -buildvcs=false -f '{{range .Imports}}{{println .}}{{end}}' $packages)
	unexpected=$(printf '%s\n' "$imports" | grep -E "^${module}/internal/" | grep -Ev "$allowed" || true)
	if [ -n "$unexpected" ]; then
		printf 'dependency boundary failed: %s\n%s\n' "$label" "$unexpected" >&2
		failed=1
	fi
}

allow_internal_imports "./internal/product/..." "^${module}/internal/product/" "product packages must depend only on product packages"
allow_internal_imports "./cmd/ai" "^${module}/internal/product/" "the ai command must depend only on product packages"
allow_internal_imports "./internal/product/telemetry" "^${module}/internal/product/evidence$" "telemetry collection may depend only on evidence storage"
allow_internal_imports "./internal/product/wirecapture" "^${module}/internal/product/(evidence|securefile)$" "wire capture stays isolated: it may depend only on evidence storage and secure files"
allow_internal_imports "./internal/product/runevidence" "^${module}/internal/product/(evidence|paths|phoenix|telemetry|wirecapture)$" "run evidence orchestration may depend only on paths, evidence storage, telemetry, wire capture, and the Phoenix view"
allow_internal_imports "./internal/product/cli" "^${module}/internal/product/(agents|broker|login|project|runevidence|shim|up)$" "CLI presentation must reach storage and capture through application services"
allow_internal_imports "./internal/product/shim" "^${module}/internal/product/telemetry$" "the container shim may depend only on the run socket contract"
allow_internal_imports "./internal/product/github" "^${module}/internal/product/securefile$" "the GitHub App client may depend only on the secure file primitive"
allow_internal_imports "./internal/product/modelproxy" "^${module}/internal/product/securefile$" "the model proxy may depend only on the secure file primitive"
allow_internal_imports "./internal/product/broker" "^${module}/internal/product/(agents|awssts|checks|evidence|gateway|github|login|modelproxy|paths|phoenix|podman|securefile|telemetry|wirecapture)$" "the broker composes custody, evidence, telemetry, capture, the model proxy, GitHub and AWS access, the write gateway, check definitions, the Phoenix view, and locked Podman calls"
allow_internal_imports "./internal/product/phoenix" "^${module}/internal/product/(paths|securefile)$" "the Phoenix view may depend only on host paths and the secure file primitive"
allow_internal_imports "./internal/product/gateway" "^${module}/internal/product/(github|securefile)$" "the write gateway may depend only on the GitHub repository contract and the secure file primitive"
allow_internal_imports "./internal/product/podman" "^$" "locked Podman calls depend on no other product package"
allow_internal_imports "./internal/product/awssts" "^$" "the AWS session client depends on no other product package"
allow_internal_imports "./internal/product/checks" "^${module}/internal/product/(github|podman|securefile)$" "check definitions, runs, and results depend only on the GitHub repository contract, locked Podman calls, and the secure file primitive"
allow_internal_imports "./internal/product/up" "^${module}/internal/product/(agents|broker|evidence|login|paths|podman|project|securefile|shim|telemetry)$" "ai up composes the project profile, image, container shim, broker client, evidence, and locked Podman calls"
allow_internal_imports "./internal/product/project" "^${module}/internal/product/(awssts|checks|github|paths|securefile)$" "the project profile is host-side owner-only configuration that names its GitHub repository, AWS role, and approved checks in the forms their clients accept"
allow_internal_imports "./internal/product/evidence" "^${module}/internal/product/securefile$" "evidence storage may depend only on the secure file primitive"
exit "$failed"
