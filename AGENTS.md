# AGENTS.md

## Project

Attune: Kubernetes operator for in-place pod resource right-sizing (VPA replacement).
Requires Kubernetes 1.32+ (In-Place Pod Resize; 1.32 alpha with feature gate, 1.33–1.34 beta enabled by default, 1.35+ GA). Built with Go 1.27.5,
controller-runtime v0.25.2, Kubebuilder v4, K8s API v0.37.2.

**Naming convention:** "Attune" (capitalized) in prose and documentation.
`attune` (lowercase) in code, packages, namespaces, Prometheus metrics
(`attune_resize_total`), CLI commands (`kubectl attune`), API groups
(`attune.io`), Helm chart names, Docker images, and URLs.

## Commands

- Install deps: `go mod download`
- Build: `make build`
- Build plugin: `make build-plugin`
- Build image: `make docker-build IMG=attune:dev`
- Test (unit): `make test`
- Test (single pkg): `go test ./internal/resize/... -race -count=1`
- Test (integration): `make test-integration`
- Test (E2E Chainsaw): `NO_COLOR=1 make test-e2e` (requires k3d cluster; NO_COLOR prevents raw ANSI codes in agent output)
- Test (E2E Go): `make test-e2e-go` (requires k3d cluster with operator + Prometheus)
- Test (E2E smoke): `make test-e2e-smoke` (requires deployed k3d/Kind cluster with operator + Prometheus)
- Test (fuzz): `make test-fuzz`
- Test (bench): `make test-bench`
- Lint: `make lint`
- Lint + fix: `make lint-fix`
- Format: `make fmt`
- Generate CRDs/RBAC: `make manifests`
- Generate deepcopy: `make generate`
- Helm chart docs: `make helm-docs-gen`
- Helm chart tests: `make helm-unittest`
- Helm lint + template validation: `make helm-lint`
- Doc defaults consistency check: `make verify-doc-defaults`
- CRD upgrade safety: `make verify-crd-upgrade-safety` (compares `config/crd/bases` with `origin/main`)
- Fast pre-commit checks: `make verify-quick` (no integration tests or govulncheck)
- Local gate: `make verify` (lint, unit and integration tests, Helm, govulncheck, generated files)
- Docs strict build: `make docs-build` (CI Docs Check; not part of `make verify`)
- Clean build artifacts: `make clean`
- Local cluster (k3d): `make k3d-create && make k3d-deploy IMG=attune:e2e`
- Local cluster (Kind): `make kind-create && make kind-deploy IMG=attune:e2e`
- Full local test (auto-provisions k3d): `make test-local`
- Local smoke test (auto-provisions k3d): `make test-local-smoke`
- E2E tests: `make test-e2e` (requires local cluster with operator deployed)

## Structure

- `api/v1alpha1/` - CRD type definitions (AttunePolicy, AttuneDefaults)
- `cmd/manager/` - Operator entry point
- `cmd/kubectl-attune/` - kubectl plugin
- `internal/controller/` - Reconciler (core business logic)
- `internal/metrics/` - Metrics collection (Prometheus, Datadog, CloudWatch), QueryBuilder interface, rate limiting
- `internal/recommendation/` - Composable estimator chain (percentile, margin, confidence, bounds, change filter)
- `internal/resize/` - In-place pod resize engine via /resize subresource
- `internal/safety/` - Post-resize safety observation and rollback
- `internal/lifecycle/` - Named phases derived from attune.io tracking annotations
- `internal/cluster/` - Cluster capability discovery (version-best feature set)
- `internal/conflict/` - HPA conflict detection
- `internal/webhook/` - Admission webhooks (defaulting + validation)
- `internal/operatormetrics/` - Operator-level Prometheus metrics (init-registered)
- `internal/validation/` - Shared validation (Prometheus address SSRF checks)
- `internal/throttle/` - Shared throttle checker interface (breaks import cycle)
- `internal/transform/` - Informer cache transform functions (strip unused pod fields to reduce memory)
- `pkg/defaults/` - Shared default-value and merge logic (used by controller + kubectl plugin)
- `config/` - Kustomize manifests (CRDs, RBAC, manager deployment)
- `charts/attune/` - Helm chart with cert-manager webhook support
- `test/integration/` - envtest-based integration tests
- `test/e2e/` - Chainsaw E2E test scenarios
- `docs/` - MkDocs documentation site

## Conventions

### Import aliases (enforced by golangci-lint importas)

Use these exact aliases; the linter rejects alternatives:

```go
corev1      "k8s.io/api/core/v1"
appsv1      "k8s.io/api/apps/v1"
metav1      "k8s.io/apimachinery/pkg/apis/meta/v1"
apierrors   "k8s.io/apimachinery/pkg/api/errors"
ctrl        "sigs.k8s.io/controller-runtime"
```

### Logging

Use `logr` structured logging exclusively. `fmt.Print` and `fmt.Fprint` are
forbidden by the linter (except in `cmd/kubectl-attune/`).

### resource.Quantity

Use `resource.ParseQuantity()` (returns error) instead of `resource.MustParse()`
(panics). Use DecimalSI format for CPU, BinarySI for memory. Use Go `time.Duration`
for all durations (e.g., `168h` not `7d`).

### Float parsing

`strconv.ParseFloat("NaN", 64)` and `strconv.ParseFloat("Inf", 64)` succeed
with nil error, returning `math.NaN()` and `math.Inf()`. All float comparisons
with NaN return false, silently disabling any threshold or guardrail that uses
the parsed value. Always check `math.IsNaN(v) || math.IsInf(v, 0)` after
`strconv.ParseFloat` in validation code.

The same guard applies at **runtime query boundaries**, not just parse-time.
Prometheus queries, API responses, and external computations can return NaN
(e.g., `0/0` in PromQL) or Inf without any string parsing involved. Any
`float64` received from an external system must be checked before comparison.
Example: `internal/safety/monitor.go` SLO query values (PR #167),
`internal/metrics/collector.go` `GetThrottleRatio` (line 349).

### Webhooks

controller-runtime v0.25.x uses typed generic interfaces. Register webhooks with:

```go
// AttunePolicy: defaulting + validation
ctrl.NewWebhookManagedBy(mgr, &attunev1alpha1.AttunePolicy{}).
    WithDefaulter(&webhook.AttunePolicyDefaulter{}).
    WithValidator(&webhook.AttunePolicyValidator{}).
    Complete()

// AttuneDefaults: validation only (costPricing fields)
ctrl.NewWebhookManagedBy(mgr, &attunev1alpha1.AttuneDefaults{}).
    WithValidator(&webhook.AttuneDefaultsValidator{}).
    Complete()
```

### CRD schema vs webhook validation

Kubebuilder markers like `+kubebuilder:validation:Minimum=1` generate
OpenAPI schema constraints in the CRD. These are enforced by the API
server at admission time, **before** webhooks run. A zero value that
violates a CRD-level `minimum` is rejected even if the webhook would
accept it. When writing tests that create CRs, always respect CRD-level
constraints; webhook-level logic cannot override them.

### CRD upgrades through OLM

OperatorHub upgrades the CRDs in the bundle. OLM holds the InstallPlan
when the new CRD removes a version, removes a field, changes a field's
type, changes scope, or marks a new field required. Add fields as
optional (`// +optional`, and do not mark them required).
`make verify-crd-upgrade-safety` compares `config/crd/bases` with
`origin/main`. Description edits and new optional fields pass. A
tighter enum, minimum, or maximum can still be rejected by the
catalog preflight.

### Pod resize

The `/resize` subresource is not available via the controller-runtime client.
Use a typed `kubernetes.Clientset` and call `UpdateResize()`:

```go
clientset.CoreV1().Pods(ns).UpdateResize(ctx, name, pod, metav1.UpdateOptions{})
```

Wrap `UpdateResize` in `retry.RetryOnConflict` (kubelet and concurrent
container resizes bump `resourceVersion`).
See `internal/resize/engine.go` `ResizePod()`.

**K8s v1.33 memory limit restriction:** Kubernetes v1.33 forbids decreasing a
container's memory limit in-place when the resize policy is `NotRequired`.
The operator handles this via `ClampMemoryLimitForPolicy` in
`internal/resize/engine.go`. K8s v1.34+ relaxed this restriction.

### Code generation

Run `make manifests` after changing CRD types or RBAC markers. Run
`make generate` after changing API types. Commit the generated output.

### Reconciler construction (contributor note)

`AttunePolicyReconciler` has required internal state (e.g. `eventDedup`).
Always create instances via `NewAttunePolicyReconciler()` (then set exported
fields like `Client`, `Scheme`, `MetricsFactory` as needed). Direct struct
literals bypass initialization and are no longer used in the test suite
(tracked in #141). This applies to any new tests or extensions.

### RBAC markers and the controller-runtime cache

Any resource accessed via the controller-runtime client (`r.Get()`, `r.List()`,
`r.Update()`) goes through the informer cache by default. The cache needs
`list` and `watch` RBAC to start its reflector. If you add a new `r.Get()`
call for a resource type, check:

1. Does the RBAC marker include `list` and `watch`? If not, add them.
2. Is the resource in `DisableFor` (`cmd/manager/main.go`)? If yes,
   Get and List bypass the cache and use the live API reader.
   A `DisableFor` resource does not need `watch`. It needs `get` for
   Get and `list` for any List.

**When changing a client call's verb** (e.g., `r.Update()` to `r.Patch()`,
or `r.Get()` to `r.List()`), the RBAC marker must also be updated. The
code compiles without the RBAC change; the failure only appears at runtime
as a "forbidden" error, which controller-runtime retries with exponential
backoff. This silently burns through timeouts and is hard to diagnose
without reading operator logs.

After changing RBAC markers, update **three places**:
- The kubebuilder marker in `internal/controller/`
- `config/rbac/role.yaml` (run `make manifests`)
- `charts/attune/templates/clusterrole.yaml` + its test

The OperatorHub CSV is not a fourth copy to edit by hand.
`make generate-olm-bundle` fills `clusterPermissions` from
`config/rbac/role.yaml` and keeps the leader-election leases rule.
The namespaced `permissions` block stays in the CSV template.
`make sync-olm-rbac` writes that same ClusterRole into the template.
Commit the template when `role.yaml` changes. The check lives in
`internal/manifests`.

**Kubebuilder RBAC markers must be in `internal/controller/`.** `controller-gen`
only scans packages specified in its invocation (typically
`internal/controller/...`). Placing a `+kubebuilder:rbac` marker in a utility
package (e.g., `internal/metrics/`, `internal/safety/`) has no effect; the marker
is silently ignored because controller-gen never reads that package. If a utility
function accesses a new API resource, add the RBAC marker to
`internal/controller/attunepolicy_controller.go` (where all other RBAC markers
live), not to the file that contains the function.

Learned from PR #269/PR #270 where `DetectClusterTLSProfile()` in
`internal/metrics/tlsprofile.go` reads `apiservers.config.openshift.io/v1`, but
the RBAC marker was initially placed in `internal/metrics/tlsprofile.go`. Running
`make manifests` produced no change because controller-gen never scanned that
package. Moving the marker to `internal/controller/attunepolicy_controller.go`
fixed it.

Currently, `DisableFor` lists Secrets and the Argo Rollout type.
A `DisableFor` resource does not need `watch`. It needs `get` for
Get and `list` for any List. Secrets are get-only. Rollout is there
so the manager starts when the Rollout CRD is missing; Get and List
use the live API reader. Do not remove Rollout from `DisableFor`.
If a later change adds a Rollout informer, add `watch` back and
handle the missing-CRD start failure. All other resources accessed
via the client need `list`/`watch`.

### Adding a new defaultable field

Fields that should be overridable by `AttuneDefaults` must use
pointer types (`*int32`, `*bool`, `*metav1.Duration`) so nil=unset
is distinguishable from zero/false. Update all 7 locations:

1. `api/v1alpha1/attunepolicy_types.go` - Add `*T` field with
   `json:"name,omitempty"` and `// +optional`
2. `api/v1alpha1/defaults.go` - Add `DefaultXxx` constant
3. `pkg/defaults/defaults.go` `ApplyBuiltInDefaults()` - Add
   nil check + default assignment
4. `pkg/defaults/defaults.go` `MergeDefaults()` - Add merge
   clause (covers both controller and kubectl plugin)
5. `internal/webhook/validation.go` - Add validation if needed
6. Run `make manifests && make generate` to regenerate CRD + deepcopy.
   After CRD/API/RBAC changes, also `make build-installer` and
   `make build-crds` so `verify-release-artifacts` stays green.
7. `cmd/kubectl-attune/main.go` `printEffectivePolicySummary` /
   `printEffectiveField` - Add a display line so
   `kubectl attune explain` shows the field

If the field also belongs in `AttuneDefaults`, add it to
`api/v1alpha1/attunedefaults_types.go` as well.

### Adding a new Prometheus operator metric

When adding a new metric to `internal/operatormetrics/metrics.go`,
update all 5 locations:

1. `internal/operatormetrics/metrics.go` - Define the metric var and
   register it in `init()`
2. The emitting call site (e.g., `internal/controller/`) - Increment
   or observe the metric at the right code path
3. `docs/reference/metrics.md` - Add the metric definition with labels
   table and an example PromQL query
4. `docs/guides/troubleshooting.md` - If the metric surfaces a user-visible
   condition (NaN data, clamped requests), add a reference and PromQL
   alert example in the relevant troubleshooting section
5. `charts/attune/files/grafana-dashboard.json` - Add a panel (or update
   an existing row) so the metric is visible in Grafana
6. `charts/attune/templates/prometheusrule.yaml` + `values.yaml` - If the
   metric indicates a condition worth alerting on, add an opt-in
   PrometheusRule alert with configurable threshold

This checklist was added after PR #177 added `attune_request_clamped_total`
and `attune_nan_inf_samples_total` to the code but missed locations 3-6.
The doc gap was caught in the cycle 18 post-cycle gate; the dashboard and
alert gaps became issues #179 and #181.

### Adding a new operator feature

When adding a new user-visible feature (e.g., SLO guardrails, scheduled
windows, startup boost), update all applicable locations. Code alone
compiles and passes tests; the documentation gaps only surface when users
try to use the feature or when improvement cycles audit docs.

1. `api/v1alpha1/attunepolicy_types.go` - Add struct/fields with
   kubebuilder markers and godoc
2. `internal/` implementation package - Core logic
3. `internal/webhook/validation.go` - Validation rules if needed
4. `internal/controller/` - Wire into reconciliation loop
5. `pkg/defaults/defaults.go` - Defaults and merge logic if fields
   are defaultable (see "Adding a new defaultable field" checklist)
6. Run `make manifests && make generate` - Regenerate CRD + deepcopy.
   After CRD/API/RBAC changes, also `make build-installer` and
   `make build-crds` so `verify-release-artifacts` stays green.
7. `docs/reference/configuration.md` - Add all new fields to the
   parameter table
8. `docs/reference/configuration.md` (Status Conditions section) -
   Document new status conditions or reason values
9. `docs/reference/metrics.md` - Document new metric label values
   (e.g., new revert reasons)
10. `docs/guides/` - Add or update the feature guide (e.g.,
    `slo-guardrails.md`, `auto-mode.md`)
11. `docs/getting-started/quickstart.md` - Mention the feature in the overview
12. `docs/guides/troubleshooting.md` - Add diagnostic entries for
    common user-visible failure modes
13. `docs/architecture/safety.md` or relevant architecture doc -
    Explain the feature's flow and interactions
14. `docs/architecture/resize-api.md` - Update flow diagrams if the
    feature adds a new step to the resize lifecycle
15. `docs/why-attune.md` - Update feature list and
    comparison table with competitors
16. `docs/SPEC.md` - Update specification with new behavior, directory
    tree, and safety checklists
17. `test/e2e/` - Add Chainsaw E2E test for the feature
18. `charts/attune/` - Helm values, templates, and tests if the
    feature has configurable knobs

This checklist was added after SLO guardrails (PR #306) required
updates across 15+ files that took 4 improvement cycles to fully
flush out. Each cycle found 2-5 stale doc references that the
previous cycle missed.

### Helm values.yaml comments (helm-docs format)

`helm-docs` reads `# --` comments from `values.yaml` to generate README
parameter tables. Multi-line descriptions must use `# --` only on the
first line; continuation lines use `#` without `--`:

```yaml
# -- First line of the description.
# Continuation text on the second line.
# More continuation text.
someValue: "default"
```

Using `# --` on every line causes helm-docs to treat each line as a
separate parameter description, producing garbled output.

### Hard process rule: Never push directly to main

**All changes — no matter how small — must go through a feature branch and Pull Request.** Direct pushes to `main` (including `git push origin main`, force-pushes, or bypassing the merge queue) are forbidden, even for the repo owner.

This applies to code, CI/workflows, Makefile, scripts, and documentation.

See the "Never Push Directly to Main (HARD RULE)" section in `~/.grok/skills/attune-contrib/SKILL.md` for the full rationale and correct workflow.

### Pull request titles and commit messages

The repository enforces semantic PR titles via [.github/workflows/pr-title.yaml](.github/workflows/pr-title.yaml) (the `amannn/action-semantic-pull-request` action).

- Allowed types: `feat`, `fix`, `docs`, `ci`, `refactor`, `test`, `chore`, `perf`, `build`, `revert`.
- The subject (text after `type: `) **must start with a lowercase letter** (`subjectPattern: ^[a-z].+$`).
  - Good: `fix: e2e nightly RealisticLoad timeout + safe cache keys for secrets (no SHA256)`
  - Bad: `fix: E2E nightly ...` (capital E fails the regex and blocks the PR immediately).
- The check runs on PR open/edit/synchronize and validates the PR title (and frequently the head commit message).
- Dependabot PRs are automatically exempted by the workflow.
- Always commit with `-s` (`git commit -s` or `git commit --amend -s`) so DCO passes. Never leave unexpanded shell like `$(git config user.name)` in the `Signed-off-by` line.

When creating branches, commits, or PRs, make the first line a valid semantic title so the gate passes on the first attempt. This avoids immediate CI failures and repeated title edits.

### Handling Dependabot PRs (Scorecard hygiene + minimal babysitting)

Dependabot PRs (#348, #349 etc.) are important for **Dependency-Update-Tool (10)** and overall supply-chain health on Scorecard. We keep high scores on **CI-Tests (10)**, **Branch-Protection (currently 8)**, **Token-Permissions**, and DCO-related hygiene by ensuring:

- Every Dependabot change still runs (and must pass) the full relevant CI.
- DCO is enforced on real changes.
- We avoid patterns that regress Branch-Protection or CI-Tests.

**How to help an open Dependabot PR without hurting Scorecard or creating more work:**

1. **Never merge `main` into the dependabot branch** (or click "Update branch" if it produces a merge commit). Merge commits have non-bot authors and lack `Signed-off-by`, so they fail DCO even though the bot commit itself is skipped.
2. **Always rebase cleanly** (use the helper for convenience):
   ```bash
   scripts/rebase-dependabot.sh 348
   # or
   scripts/rebase-dependabot.sh origin/dependabot/...
   ```
   Or manually:
   ```bash
   git fetch origin
   git checkout -B temp-dependabot origin/dependabot/...
   git rebase origin/main
   git push origin HEAD:dependabot/... --force-with-lease
   ```
3. The DCO workflow now explicitly skips merge commits (in addition to `[bot]` authors) so that occasional update accidents don't block PRs, while the meaningful diff commit still satisfies the spirit of the rule.
4. After a clean rebase/push, new workflow runs will use the latest workflow definitions.
5. Let `dependabot-auto-merge.yaml` (`pull_request_target`) handle approval
   and auto-merge. It approves with `GITHUB_TOKEN` and enables
   `--auto --squash` with the release App token for all semver types
   (patch, minor, and major). The App token is required so the squash
   merge to main is not a `GITHUB_TOKEN` push (those do not re-trigger
   Docs, Scorecard, or Release Please on main). `auto-approve.yaml` (`pull_request`)
   excludes `dependabot[bot]` because secrets are unavailable in that context.
6. After a merge to main, `dependabot-auto-merge.yaml` rebases behind
   Dependabot PRs with the App token (`hack/rebase-outdated-dependabot.sh`:
   git rebase + `--force-with-lease`). It lists Dependabot PRs then
   `GET /pulls/N` so GitHub computes `mergeable_state` (the list
   endpoint often returns `unknown` and would skip everyone). Do **not**
   comment `@dependabot rebase`: Dependabot rejects GitHub Apps
   ("only users with push access"). Do **not** push with `GITHUB_TOKEN`:
   that does not start PR CI. Required because the ruleset has
   `strict_required_status_checks_policy: true`. Dependabot
   `rebase-strategy: auto` can lag for hours. To hurry one PR, run
   `scripts/rebase-dependabot.sh N` (human/owner token).
7. After a Dependabot merge, do **not** `gh workflow run CI --ref main`
   (or Security). The PR already ran the test matrix on an up-to-date
   branch. A dispatch is a second compile of the same tree. Docs deploy
   still runs on `push` to main. If that push was a `GITHUB_TOKEN` squash
   and Docs did not start, dispatch **Docs** only:
   `gh workflow run Docs --ref main`.

**Grouped updates and semver classification:** `dependabot/fetch-metadata`
classifies grouped updates by the **highest** semver type in the group. If
any package has a major bump (e.g. `actions/cache` v5 to v6), the entire
group is classified as `version-update:semver-major`. Do not gate auto-merge
on `update-type`; CI is the real safety gate.

**Why this protects the best possible Scorecard:**

- CI-Tests stays at 10 only if real tests run on the changes that get merged.
- Branch-Protection already requires up-to-date branches + status checks on main.
- Adding broad skips or risky auto-rebase jobs (GITHUB_TOKEN pushes don't retrigger workflows reliably) has historically caused "limbo" states and lower effective scores.
- Token-Permissions warnings are minimized by scoping writes only where gh commands truly need them (see the dependabot-auto-merge and auto-approve jobs).

See also:
- `.github/workflows/dependabot-auto-merge.yaml` (App-token git rebase of behind PRs after main push; docker PRs sync `go.mod` with `--root`)
- `.github/workflows/dco.yaml` (bot + merge-commit skips)
- `pr-title.yaml` (Dependabot is exempted from semantic title)

When in doubt, prefer letting Dependabot open a fresh PR on conflict rather than force-updating an old one.

**Go patch releases:** `go.mod` (`go X.Y.Z`) and the Dockerfile
(`golang:X.Y.Z@sha256:...`) must stay on the same patch. `setup-go` and
govulncheck read `go.mod`; Dependabot docker PRs only bump the image.
`hack/verify-go-version-sync.sh` enforces the match. The Dependabot
auto-merge workflow copies the script to `/tmp` (do not run PR-controlled
files) then must call `--write --root "$GITHUB_WORKSPACE"`. Without
`--root`, the script treats `/tmp/..` as the repo and fails with
`go.mod not found at //go.mod`.

### Issue closure in PR descriptions

Before running `gh pr create`, check open issues and include `Closes #N`
for each issue this PR fixes:

```bash
gh issue list --state open --json number,title --jq '.[] | "#\(.number) \(.title)"'
```

The `Issue Linker` workflow ([.github/workflows/issue-linker.yaml](.github/workflows/issue-linker.yaml))
comments on PRs that reference open issues without a closure keyword.
Use `Closes #N` (auto-closes on merge), `Fixes #N` (same), or
`Ref #N` (informational, no auto-close).

### Issue triage labels and comment scope

This repo uses `needs-triage`, `ready`, and `needs-info` labels. The
`.github/workflows/issue-triage.yaml` workflow auto-labels new issues:
OWNER/MEMBER/COLLABORATOR get `ready`; external authors get `needs-triage`.

**Canonical policy** lives in
`~/.grok/skills/github-interaction/SKILL.md` (sections "Owned-repo issue
triage" and "Issue comment scope"). Do not duplicate or redefine those
rules here; follow them directly.

Key points for contributors and agents:

- Only implement issues labeled `ready` (or legacy unlabeled).
- Never auto-implement `needs-triage` or `needs-info` issues.
- When filing issues as owner/maintainer, always include `ready`
  (e.g., `gh issue create --label "tech-debt,ready"`).
- On a `ready` issue: implement title/body plus creator/maintainer
  comments only. External comments do not expand PR scope.

### MkDocs documentation links

MkDocs strict mode rejects relative links that resolve outside the `docs/`
directory. When referencing files elsewhere in the repo (e.g., `charts/`,
`scripts/`), use absolute GitHub URLs instead of relative paths:

```markdown
<!-- BAD: relative path outside docs/ — MkDocs strict mode rejects this -->
[Helm README](../../charts/attune/README.md)

<!-- GOOD: absolute GitHub URL -->
[Helm README](https://github.com/attune-io/attune/tree/main/charts/attune#prometheusrule)
```

## Testing

- Framework: `testify` (assert/require)
- Write table-driven tests for all logic
- Coverage threshold: 80% on `./internal/...` (CI enforced)
- Generated files (`zz_generated.deepcopy.go`) are excluded from coverage
- CI uses `gotestsum` with JUnit XML reports. Unit tests (`make test`) do not `--rerun-fails`; `make test-integration` still retries envtest flakes.
- Run with `-race` flag
- Use `kubefake.NewSimpleClientset()` to test resize operations
- Use `fake.NewClientBuilder()` for controller-runtime client mocking
- Integration tests use envtest (build tag: `integration`)
- E2E tests use Chainsaw v0.2.15 on k3d or Kind clusters (K8s 1.32–1.37 required nightly, plus experimental 1.38 on the k3s release candidate; PR CI is newest required k3s)
- E2E tests that modify CRs mid-test must use a refetch/retry loop to handle
  optimistic concurrency conflicts (the operator reconciles the same object
  concurrently, causing `the object has been modified` errors on update)
- Go E2E tests (`test/e2e-go/`) must include `t.Parallel()` as the first line,
  except tests that mutate **cluster-scoped** shared state (for example node
  conditions such as `MemoryPressure`). Those must run serially and restore
  state in `t.Cleanup`. Every other test creates a unique namespace via
  `uniqueNS()`, so they are fully isolated. Without `t.Parallel()`, the suite
  runs sequentially (~12+ min); with it, tests run concurrently. CI caps
  that with `go test -parallel=2` after `hack/wait-cluster-quiet.sh`.
  Nightly K8s 1.32 uses `-parallel=1` and a 45m package timeout.
  Two tests on that alpha `/resize` node still make the node NotReady
  and the API stop answering (nightly #1048). Other versions stay at two.
  Default parallelism is the runner CPU count, which schedules more 500m
  pods than one k3d node can hold, and the package timeout then kills
  tests still queued (nightly #921). The suite timeout is 30m, 45m on 1.32.
  `TestMain` keeps a 50m context (`e2eSuiteDeadline`) so it outlives
  those package timeouts. A shorter context cancels every later test at once.
- E2E test policies must use `Cooldown: 1m` (the minimum) to avoid long requeue
  delays during data collection.
- E2E test pods should use Burstable QoS (requests only, no CPU/memory limits)
  unless testing QoS behavior specifically. Guaranteed QoS pods are harder to
  schedule when several parallel tests compete for the CPUs on the one
  k3d node. Keep CPU requests at or below 300m per test pod. CI still
  runs only two Go E2E tests at a time because many fixtures request 500m.
- E2E wait helpers (`waitForDeploymentReady`, `waitForResize`, etc.) must
  log diagnostic state on timeout (pod phase, container state, events).
  Silent timeouts make CI failures undiagnosable.
- `waitForResize` returns when `Workloads.Resized > 0`. That counter is
  per-workload: one successful container is enough. Multi-container tests
  must poll live requests (`waitForNamedContainersCPUDecrease`) instead of
  a one-shot List after `waitForResize`. Read pods via Clientset so the
  informer cache cannot hide a just-written `/resize` spec.
- OneShot, ScaleUp, and Paused must count live Clientset CPU decreases
  (strictly below start; pin MaxAllowed below start). Do not treat
  `Workloads.Resized` or `cpu != start` as proof. Paused proof is
  `TestE2E_Paused_StopsAfterResize`: after Ready reason `Paused`, it
  tightens CPU `maxAllowed` below the live Clientset request and holds
  that CPU and memory snapshot with `stayTrue` for 70s. Reading the
  Ready reason once is not proof.
- Do not call `time.Sleep` in `*_test.go`. Block on a channel the test
  closes when the event happens, or poll with `require.Eventually` or
  `wait.PollUntilContextTimeout`. `make check-test-sleeps` enforces this
  (`hack/check-test-sleeps.sh`). `hack/test-sleep-allowlist.txt` has no
  rows unless a call cannot wait on an event. A row is the repo-relative
  path, a tab, the call count, a tab, and the reason.
- A function that only maps an HPA metric, a conflict, or a scale state
  to a result is table-tested in that package. A cluster test may show
  that the reconciler calls it. The cluster test is not the spec of the
  mapping. Examples: `CheckHPAConflict`, `classifyWorkloadScale`, and
  `TestRetuneHPAMemory_ObjectAndAverageValueStay`.
- Template persistence `AfterSuccessfulResize` E2E must accept a CPU **or**
  memory template change. A successful memory-only resize (512Mi to 64Mi)
  still patches the template and writes `TemplatePatched`. Requiring
  `requests.cpu != 500m` times out when CPU stays at start. Pin
  `maxAllowed` below the start request so load cannot recommend `1`.
- Go E2E tests that wait on `explanation.*.finalAdjustment` must warm
  cAdvisor (`waitForCadvisorMetrics`) before creating the policy and dump
  recs/explanation on timeout. CPU explanation is missing until CPU
  samples reach `minimumDataPoints`; memory-only recs are not enough for
  a CPU `burstSensitivity` assert.
- Chainsaw assertions must target **stable** operator states, not transient
  ones. With `minimumDataPoints: 1`, the operator can transition from
  `InsufficientData` to `Monitoring` within seconds. A static assert on
  the transient state races with the reconcile loop and intermittently
  times out. Use script-based assertions that accept multiple valid states
  when the assertion target can change during the poll window.
- When an E2E test fails intermittently in the nightly K8s version matrix,
  check the failure pattern across multiple runs before blaming a specific
  version. If the failure rotates randomly across versions, the root cause
  is NOT version-specific; look for test setup differences instead.
- **Testify `%%` escaping:** Testify `assert.*` functions only apply
  `fmt.Sprintf` to the message when `len(msgAndArgs) > 1` (i.e., format
  args are passed alongside the message string). With a single message
  string, `%%` prints literally as `%%`. Use plain `%` when there are no
  format args; use `%%` only when format args are present.

  ```go
  // WRONG: single message arg, no Sprintf, %% prints literally
  assert.Equal(t, 250, v, "50%% cap from 500m")

  // CORRECT: no format args, use plain %
  assert.Equal(t, 250, v, "50% cap from 500m")

  // CORRECT: format args present, Sprintf runs, %% needed
  assert.InDelta(t, 0, diff, 5,
      "within 5%% of 2Gi (got %.1f%% diff)", v, d)
  ```

- **Deterministic Prometheus data in E2E tests:** Use `vector(1)` (or
  `vector(N)`) as a PromQL query that always returns a fixed value without
  waiting for real metric scrapes. Useful for testing features that evaluate
  PromQL queries (e.g., SLO guardrails). Example: set `query: "vector(1)"`
  with `threshold: "0.5"` to guarantee a breach, or `query: "vector(0)"`
  to guarantee no breach. See `test/e2e/slo-guardrails/chainsaw-test.yaml`.

## CI

- Runs on **GitHub-hosted runners** (`ubuntu-latest`) by default
- Fuzz tests: `scripts/run-fuzz.sh` (30s per target via `FUZZTIME`; coverage-guided).
  Retries once only on pure `context deadline exceeded` flakes (golang/go#75804);
  never retries real crashes/asserts. Classifier tests: `scripts/test_run_fuzz.sh`
- E2E Nightly runs the K8s version matrix (1.32–1.37 required, plus
  experimental 1.38 on `rancher/k3s:v1.38.0-rc3-k3s1`) in parallel
  (max-parallel: 7); each version creates a fresh k3d cluster.
  1.32 stays for the alpha `/resize` feature-gate path. Promote 1.38
  after `v1.38.0+k3s1` is a stable k3s release and that cell is green.
- Main CI runs are not canceled. A new push to an open pull request
  cancels that pull request's in-progress CI run.

## Safety

- Never commit secrets, API keys, or `.env` files (gitleaks runs in CI)
- Run `make manifests && make generate` before committing CRD/API changes
- After CRD/API/RBAC changes, refresh tracked release manifests when
  `make verify-release-artifacts` fails: `make build-installer` and
  `make build-crds`, then `git add -f dist/install.yaml dist/crds.yaml`.
  PR CI's "CRD Freshness Check" enforces this (see #454).
- Run `make verify` before committing (lint, tests, Helm, govulncheck, generated files). Docs or Helm file changes also need `make docs-build`. Benchmarks, end-to-end tests, the image build, workflow lint, and link check stay in GitHub Actions.
- After running `make deploy`, `make k3d-deploy`, or `make kind-deploy`, restore
  `git checkout config/manager/kustomization.yaml` before committing
  (kustomize edit set image mutates this file)
- Ask before adding new dependencies
- Ask before destructive cluster operations (delete namespaces, CRDs)
- The operator manages live pod resources; always test resize logic on a
  local cluster (`make k3d-deploy` or `make kind-deploy`) before pushing changes to resize or
  safety packages
