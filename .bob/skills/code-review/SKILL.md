---
name: code-review
description: Use when reviewing a pull request, a diff or a code change in ibm-licensing-operator (Go, controller-runtime, Operator SDK, Ginkgo/Gomega + envtest). This is the skill used by the automated Bob review in the Tekton PR pipeline. Lists what to flag at each severity and what to skip.
---

# PR code review for ibm-licensing-operator

Project rules for the automated Bob review that runs in the Tekton PR pipeline (`bob-review`,
configured in `.bob-review.yaml`). A reviewer applies these on top of its own method. They add checks and
narrow what is reported. They do not change how the review is run or what the output looks like.

## Stack
- Go 1.26 + controller-runtime v0.23, Operator SDK / Kubebuilder v4
- Core APIs: `IBMLicensing` (`operator.ibm.com/v1alpha1`), `IBMLicensingMetadata`, `IBMLicensingDefinition`, `IBMLicensingQuerySource` (`api/v1`), `k8s.io/api`, `k8s.io/apimachinery`
- Optional integrations probed at startup: gateway-api, ODLM `OperandRequest` / `OperandBindInfo`, OperatorGroup, Namespace Scope, Prometheus
- Testing: Ginkgo v2 + Gomega with `envtest` against a real cluster
- Linters/Checks: `golangci-lint`, `lll` (line length 250), `yamllint`, `shellcheck`, `detect-secrets`

## Report as must-fix
- Security flaws, hardcoded credentials, tokens, secrets, or internal URLs in manifests, code, or logs
- Swallowed errors on reconcile paths (ignoring returned errors without logging or returning to controller-runtime)
- Nil pointer dereferences on optional `IBMLicensing` spec fields (many are pointers or inlined structs) or metadata
- Unsynchronized shared state across reconcile loops or background goroutines (`operatorgroup_cleaner.go`, `operandrequest_*`)
- Resource leaks (unclosed response bodies, unreleased locks, unstopped timers or goroutines)
- Breaking CRD schema or API changes without defaulting or migration, or `api/` / RBAC marker changes without regenerated CRDs, RBAC and `bundle/`
- Code that assumes an optional CRD (gateway-api, ODLM, Namespace Scope) exists without the startup/capability check
- RBAC broader than needed, or new API calls without matching `+kubebuilder:rbac` markers

## Report as should-fix
- Reconciler side-effects executed out of order, or an error path that does not return the `(reconcile.Result, error)` of the failing `reconcile*` step
- Objects built or diffed inside the reconciler instead of `controllers/resources/`
- Missing unit or envtest coverage for non-trivial new reconcile or resource-builder logic
- Behavior of the active-instance selection (oldest CR wins) or the Cloud Pak / Namespace Scope coexistence rules changed unintentionally
- Version changes not kept in sync (`CSV_VERSION` in `Makefile` and `version/version.go`)

## Report as suggest
- Simpler branching or removal of redundant helper logic
- Reuse of existing helpers in `controllers/resources/`
- Naming clarity for resources and variables

## Do NOT report
- Style, formatting, whitespace, or import order (handled by `go fmt`, `goimports`, `golangci-lint`, `lll`)
- Generated files: `zz_generated.deepcopy.go`, `config/crd`, `config/rbac`, `bundle/`, `deploy/`, `helm-*` output
- Long-standing patterns in unchanged code
- Pre-existing issues outside the change set
