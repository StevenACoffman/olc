# git actions

`git actions` is a Khan Academy CLI command that lets developers run GitHub Actions workflow
jobs and steps locally, before pushing a PR. It is invoked as `git actions` because the
binary is named `git-actions` (Git treats any `git-<name>` binary on `$PATH` as a
subcommand). It does **not** use [nektos/act](https://github.com/nektos/act).

---

## Entry Point

`bin/git-actions` is a seven-line Node.js script:

```js
#!/usr/bin/env node
const {run: setup} = require('../build/set-up/set-up');
setup().then(() => {
    require('../node_modules/actions-workflow-tools/bin/run');
});
```

It does two things in sequence:

1. **Setup** (`set-up/set-up.ts`) — verifies you are inside a git repo, then ensures
   credentials are in place: JIRA auth, Google Cloud auth, and GitHub auth. Each auth step
   is interactive if the token is missing or expired.
2. **Delegation** — hands off entirely to `actions-workflow-tools` (`bin/run.js`), a Khan
   Academy npm package installed from `Khan/actions-workflow-tools#v1.2.4`. The OLC
   codebase contributes no execution logic of its own.

---

## What `actions-workflow-tools` Provides

The package has two distinct modes.

### Mode 1: Workflow Preprocessor (`make-workflows`)

The preprocessor reads YAML files from `.github/workflow-templates/` and writes standard
GitHub Actions YAML to `.github/workflows/`. It extends the GitHub Actions YAML format with
four custom keys that have no meaning to GitHub itself — they are compile-time abstractions
that the preprocessor expands away.

#### `include:` — Cross-file setup sharing

```yaml
# workflow-templates/pr-actions.yml
include:
  - _setup.yml   # _ prefix = template-only, never run directly
```

The included file's `setup:` block is merged into the current file before any other
processing. This lets teams define shared setup recipes in one place.

#### `setup:` — Reusable step groups with dependency resolution

Setup blocks are named groups of steps that jobs or individual steps can declare as
dependencies. Blocks can depend on other blocks, forming a DAG. The preprocessor resolves
the DAG using Kahn's topological sort and emits the steps in correct order, deduplicated.

```yaml
# _setup.yml
setup:
  checkout:
    - uses: actions/checkout@v1
      name: get the repo
  yarn:
    setup: checkout        # yarn depends on checkout
    steps:
      - run: yarn

# pr-autofix.yml (template)
jobs:
  autofix:
    steps:
      - name: Rebuild workflows
        setup: yarn        # pulls in checkout → yarn, in order
        paths: .github/workflow-templates/**
        run: node ./bin/make-workflows.js
      - name: Run prettier
        setup: yarn        # yarn already present; not duplicated
        run: prettier --write .
```

Compiled output:

```yaml
jobs:
  autofix:
    steps:
      - uses: actions/checkout@v1       # checkout (unconditional root)
        name: '▶️ Setup checkout: get the repo'
      - id: paths__github_workflow_templates_
        name: 'Check paths: .github/workflow-templates/**'
        run: |
          BASE=${GITHUB_BASE_REF:-HEAD~1}
          if [[ -n $(git diff --name-only refs/remotes/origin/$BASE --relative \
            | grep '^\.github/workflow-templates/.*$') ]]; then
            echo "changed=true" >> $GITHUB_OUTPUT; exit 0
          fi
          echo "changed=false" >> $GITHUB_OUTPUT; exit 0
      - run: yarn                        # yarn (unconditional: prettier needs it always)
        name: '▶️ Setup yarn: '
      - name: Rebuild workflows
        run: node ./bin/make-workflows.js
        if: steps.paths__github_workflow_templates_.outputs.changed == 'true'
      - name: Run prettier
        run: prettier --write .         # no if: — no paths: constraint
```

Notice that `yarn` has no `if:` condition even though one step uses it only conditionally.
The preprocessor's **path propagation** rule is: a setup step becomes unconditional as soon
as any step that depends on it lacks a `paths:` constraint. This is correct — you cannot
skip `yarn install` for "Run prettier" just because the other step is path-gated.

When multiple path-gated steps share a setup, the setup's condition is the OR of all their
path conditions:

```yaml
# step "first" has paths: "*.js", step "second" has paths: "*.java", both need setup "two"
# compiled setup "two" gets:
if: "steps.paths__js.outputs.changed == 'true' || steps.paths__java.outputs.changed == 'true'"
```

#### `paths:` — Per-step file path filtering

`paths:` on a step compiles to a shell step that runs `git diff --name-only` and sets
`changed=true/false` on `$GITHUB_OUTPUT`. The actual step then gets an `if:` referencing
that output. Glob syntax:

| Pattern | Regex equivalent |
|---------|-----------------|
| `*` | `[^/]*` (no slashes) |
| `**` or `**/*` | `.*` (any path) |
| `.` | `\.` (escaped) |

#### `bail_if:` — Early exit without failure

`bail_if:` on a step means "if this condition is true, skip all subsequent steps but exit
the job successfully (not failed)." It is compiled by auto-assigning an `id` to the step
and prepending `!(condition)` to every subsequent step's `if:`.

```yaml
# template
- uses: Khan/pull-request-comment-trigger@1.0.0
  bail_if: outputs.triggered != 'true'
  with:
    trigger: '#build/android'
- name: Build Android
  run: ./build-android.sh

# compiled
- uses: Khan/pull-request-comment-trigger@1.0.0
  id: bail_if_1
  with:
    trigger: '#build/android'
- name: Build Android
  run: ./build-android.sh
  if: "!(steps.bail_if_1.outputs.triggered != 'true')"
```

All four custom keys (`setup:`, `paths:`, `bail_if:`, `include:`) are stripped before the
output YAML is written, so the compiled `.github/workflows/` files are valid standard
GitHub Actions YAML.

---

### Mode 2: Local Runner (`git actions` / `bin/run.js`)

The runner reads from **`.github/workflow-templates/`** (the pre-compilation source files,
not `.github/workflows/`), so it can honour the custom `setup:`, `paths:`, and
`local:` properties at runtime without needing to compile them first.

#### Usage

```
git actions                     # default: runs autofix + lint + unit (alias: prepare/pr)
git actions lint                # run jobs whose ID fuzzy-matches "lint"
git actions unit                # run jobs whose ID fuzzy-matches "unit"
git actions autofix             # run jobs whose ID fuzzy-matches "autofix"
git actions prepare             # alias → autofix + lint + unit
git actions pr                  # alias → autofix + lint + unit
git actions test                # alias → unit
git actions step flow-coverage  # run the step named/ID'd "flow-coverage"
git actions --exact "Eslint"    # exact step name match
git actions --all lint          # run ALL matching steps, not just best match
git actions -v lint             # verbose output
git actions help                # show help
```

Type aliases defined in `run.js`:

```js
const typeAliases = {
    test:       ['unit'],
    'test:long':['unit:long'],
    prepare:    ['autofix', 'lint', 'unit'],
    pr:         ['autofix', 'lint', 'unit'],
};
```

#### Execution flow

1. **Git root** — `git rev-parse --show-toplevel`
2. **Base ref** — `actions-utils/get-base-ref` finds the merge base; sets `GITHUB_BASE_REF`
3. **Changed files** — `gitChangedFiles(baseRef, topLevel)` → repo-relative paths
4. **Load templates** — reads all `.yml` files in `.github/workflow-templates/`, skipping
   `_`-prefixed files
5. **Filter by trigger** — only considers workflows with `on: pull_request`; if the
   workflow's `on.pull_request.paths:` doesn't match changed files, the workflow is skipped
6. **Match jobs/steps** — fuzzy word-boundary regex match against the argument
7. **Run sequentially** — jobs run one at a time; steps within a job run one at a time

#### Fuzzy matching

Job matching uses a word-boundary regex: `(^|[^a-zA-Z0-9])type($|[^a-zA-Z0-9])`.
`lint` matches `lint_and_unit` (underscore is a boundary) but not `flint`.

Step matching uses a priority ranking:

| Priority | Match condition |
|----------|----------------|
| 0 (best) | `step.id` or `step.name` matches (whole-word regex, or exact with `--exact`) |
| 1 | `step.uses` owner/repo matches needle exactly |
| 2 | Repo name portion matches needle exactly |
| 2 + len | Repo name starts with needle (shorter = better rank) |

#### Path filtering at runtime

The runner reimplements the preprocessor's glob→regex conversion at runtime against the
changed-files list. Path filtering happens at two levels:

- **Workflow level**: `on.pull_request.paths` checked against changed files; entire workflow
  skipped if no match
- **Step level**: `step.paths` checked; step silently skipped if no match

#### Step-local properties (runtime only, stripped from compiled YAML)

| Property | Meaning |
|----------|---------|
| `local: false` | Never run this step locally; silently skipped |
| `local_env_flag: VAR` | Only run if `$VAR` is set in environment |
| `local_cache_directory: path` | Override `.actions-cache` directory for this step's action download |

#### Running `uses:` steps (JS actions)

When a step has `uses: owner/repo@ref`, the runner:

1. Downloads the repo as a tarball (via `download-git-repo`) to
   `<workspace>/node_modules/.actions-cache/<sanitized-name>`
2. Reads `action.yml`, checks that `runs.using` matches `/^node/` — otherwise throws
   `"Can only run node actions"`
3. Converts `step.with` entries to `INPUT_<UPPERCASE_KEY>` env vars
4. Spawns `node <runs.main>` as a child process in the workspace root

The cache is a simple filesystem check (`if (!fs.existsSync(target))`). There is no cache
invalidation — delete the `.actions-cache` directory to force a re-fetch.

#### Error detection

Child process output is scanned for lines matching `/^:error:/gm`. Each match increments an
error counter. A non-zero exit code sets `failed: true` and aborts the job immediately. A
zero exit code with errors > 0 lets the job continue but reports the count. All output is
indented with `|  ` for visual nesting.

#### Environment variables set

Only two env vars are injected:

- `GITHUB_BASE_REF` — the detected merge-base branch
- `FORCE_COLOR=1` — on all child processes

**Nothing else.** The standard `GITHUB_ACTIONS`, `GITHUB_SHA`, `GITHUB_TOKEN`,
`GITHUB_OUTPUT`, `GITHUB_ENV`, `RUNNER_OS`, etc. are deliberately absent. Khan's action
scripts use the absence of `GITHUB_ACTIONS` as a signal that they are running locally and
should adjust their behaviour accordingly.

---

## Comparison with nektos/act

[nektos/act](https://github.com/nektos/act) is a general-purpose local GitHub Actions
runner written in Go. It runs jobs inside Docker containers and aims to replicate the full
GitHub Actions environment as faithfully as possible.

### Execution model

| | `actions-workflow-tools` | `nektos/act` |
|---|---|---|
| **Runtime** | Node.js child processes, no containers | Docker containers (one per job) |
| **Isolation** | None — full user filesystem/permissions | Docker isolation per job |
| **Reads from** | `.github/workflow-templates/` (pre-compilation source) | `.github/workflows/` (standard YAML) |
| **Invocation** | `git actions [type]` | `act [event] [-j job]` |
| **Docker required** | No | Yes |

### Supported action types

| Action type | `actions-workflow-tools` | `nektos/act` |
|---|---|---|
| `runs: using: node12/16/20` | ✅ (uses system `node`, ignores version) | ✅ (correct version via Docker) |
| `runs: using: composite` | ❌ fails (`using` ≠ `/^node/`) | ✅ full support |
| `runs: using: docker` | ❌ fails | ✅ full support |
| `uses: docker://image` | ❌ fails | ✅ full support |
| Reusable workflows (`workflow_call`) | ❌ not supported | ✅ full support |

### GitHub Actions feature support

| Feature | `actions-workflow-tools` | `nektos/act` |
|---|---|---|
| **Shell `run:` steps** | ✅ spawned via `shell: true` | ✅ in Docker |
| **`${{ expression }}` evaluation** | ❌ passed through as literal strings | ✅ full expression interpreter |
| **`if:` conditions on steps/jobs** | ❌ not evaluated | ✅ evaluated |
| **`needs:` job dependency graph** | ❌ jobs matched by name only | ✅ topologically sorted |
| **Matrix strategy** | ❌ not supported | ✅ full cross-product + include/exclude |
| **Services** | ❌ not supported | ✅ Docker network + service containers |
| **Secrets injection** | ❌ none | ✅ via `-s key=value` or `.secrets` file |
| **Variables (`vars` context)** | ❌ none | ✅ via `--var` or `--var-file` |
| **`GITHUB_OUTPUT` / step outputs** | ❌ not wired up | ✅ full file-command support |
| **`GITHUB_ENV` / env propagation** | ❌ not wired up | ✅ |
| **Artifacts** | ❌ not supported | ✅ built-in local artifact server |
| **Action caching (`actions/cache`)** | ❌ not supported | ✅ built-in bbolt-backed cache server |
| **Workflow commands (`::error::` etc.)** | ⚠️ partial (`:error:` counted, not dispatched) | ✅ full command dispatcher |
| **Step `timeout-minutes:`** | ❌ | ✅ |
| **`continue-on-error:`** | ❌ | ✅ |
| **`defaults.run.shell`** | ❌ | ✅ |
| **Concurrency groups** | ❌ | ⚠️ parsed but silently ignored |
| **OIDC tokens** | ❌ | ❌ |
| **Environment protection rules** | ❌ | ❌ |
| **`workflow_run` trigger** | ❌ | ❌ |
| **`schedule:` trigger** | ❌ | ❌ (on-demand only) |

### Environment variables provided

| Variable | `actions-workflow-tools` | `nektos/act` |
|---|---|---|
| `GITHUB_BASE_REF` | ✅ | ✅ |
| `GITHUB_ACTIONS` | ❌ (intentionally absent) | ✅ (`true`) |
| `ACT` | ❌ | ✅ (`true`) — the standard act-detection var |
| `CI` | ❌ | ✅ |
| `GITHUB_SHA`, `GITHUB_REF`, `GITHUB_REPOSITORY` | ❌ | ✅ |
| `GITHUB_TOKEN` | ❌ | ✅ (from `gh` CLI token) |
| `GITHUB_OUTPUT`, `GITHUB_ENV`, `GITHUB_PATH` | ❌ | ✅ |
| `RUNNER_OS`, `RUNNER_TEMP`, `RUNNER_TOOL_CACHE` | ❌ | ✅ |

The absence of `GITHUB_ACTIONS` in `actions-workflow-tools` is **intentional** — Khan's
own action scripts detect this absence and switch to a local-friendly mode. `nektos/act`
does the opposite: it sets `ACT=true` as the detection mechanism so that actions can opt
into act-specific behaviour while still seeing a fully populated GitHub environment.

### Remote action caching

| | `actions-workflow-tools` | `nektos/act` |
|---|---|---|
| **Cache location** | `node_modules/.actions-cache/<name>` | Docker image layers |
| **Cache key** | Sanitized `owner/repo#ref` path | Image tag |
| **Invalidation** | None — manual directory deletion required | Docker image management |
| **Download mechanism** | `download-git-repo` (tarball) | Git clone into container |

### Summary

`actions-workflow-tools` is purpose-built for a narrow, high-value use case: running
Khan Academy's JS-based linters, formatters, and test runners locally before pushing,
without requiring Docker. It is fast to start, requires no configuration beyond auth, and
integrates the preprocessor's custom `setup:`/`paths:` abstractions at runtime — things
`nektos/act` has no concept of.

Its limitations are significant outside that use case: no Docker, no composite actions, no
expression evaluation, no secrets, no step outputs, no matrix. Any workflow that relies on
these features cannot run under `actions-workflow-tools`.

`nektos/act` covers almost the full GitHub Actions surface area (the main gaps are OIDC,
`workflow_run`, schedule triggers, concurrency enforcement, and environment protection
rules). It requires Docker and is substantially heavier to set up and run, but it can
execute workflows that are impossible for `actions-workflow-tools` to handle.

---

## Appendix: Approximating `git actions` with `gh act`

### What `gh-act` is

`gh-act` (`nektos/gh-act`) is a GitHub CLI extension that distributes the `nektos/act`
binary as the `gh act` subcommand. It is a three-file packaging shim with no source code
of its own — its release pipeline pulls the `nektos/act` source at the matching tag,
compiles it via `cli/gh-extension-precompile`, and publishes platform binaries. Running
`gh act` is identical to running `act` directly; every flag and behaviour described in the
[`nektos/act` comparison section](#comparison-with-nektosact) applies unchanged.

```
gh extension install nektos/gh-act
gh act --version   # same as: act --version
```

### The core problem

`git actions` and `gh act` read different files and operate at different abstraction levels:

| | `git actions` | `gh act` |
|---|---|---|
| **Source files** | `.github/workflow-templates/` | `.github/workflows/` |
| **Custom syntax** | Interprets `setup:`, `paths:`, `bail_if:` natively | Knows nothing about them |
| **Compiled YAML** | Not used at runtime | Required input |

You therefore cannot point `gh act` at a repo and expect `git actions` behaviour without
a compile step first. Once the templates are compiled, `gh act` can run the resulting
standard YAML — but with meaningful differences described below.

### Step-by-step setup

#### 1. Install prerequisites

```bash
gh extension install nektos/gh-act   # installs act as `gh act`
```

Docker must be running. On Apple Silicon, add this to `.actrc` to avoid architecture
warnings:

```
--container-architecture linux/amd64
```

#### 2. Compile workflow templates

`gh act` reads `.github/workflows/`, not `.github/workflow-templates/`. Compile the
templates first using the `make-workflows` binary from `actions-workflow-tools`:

```bash
# from the repo root (requires actions-workflow-tools installed)
node ./node_modules/.bin/make-workflows
# or, if installed globally:
make-workflows
```

This resolves `include:`, `setup:`, `paths:`, and `bail_if:` into standard GitHub Actions
YAML. The custom properties are stripped; `paths:` becomes explicit `git diff` shell steps
with `if:` outputs; `setup:` dependency chains become deduplicated inline steps; `bail_if:`
becomes `if:` guards on subsequent steps.

#### 3. Create a `pull_request` event file

The compiled workflows trigger on `pull_request`. Provide a minimal event JSON so `gh act`
knows the base ref — this is critical for the compiled `paths:` check steps, which use
`${GITHUB_BASE_REF:-HEAD~1}` to compute the diff:

```bash
# .github/act-event.json
{
  "pull_request": {
    "base": {
      "ref": "main"
    },
    "head": {
      "ref": "my-feature-branch"
    }
  }
}
```

#### 4. Configure `.actrc`

```
# .actrc  (in the repo root or ~/.actrc)
-P ubuntu-latest=catthehacker/ubuntu:act-22.04
--eventpath .github/act-event.json
--env GITHUB_BASE_REF=main
```

The `catthehacker/ubuntu:act-22.04` image is the standard medium-weight act image. The
full image (`catthehacker/ubuntu:full-20.04`) more closely mirrors the GitHub-hosted runner
but is several gigabytes.

#### 5. Run jobs

`gh act` uses exact job IDs, not the fuzzy aliases that `git actions` provides. Map the
`git actions` type aliases to job IDs manually:

| `git actions` command | Equivalent `gh act` commands |
|---|---|
| `git actions` *(default: prepare)* | `gh act pull_request -j autofix` then `-j lint_and_unit` |
| `git actions lint` | `gh act pull_request -j lint_and_unit` |
| `git actions unit` | `gh act pull_request -j lint_and_unit` *(or separate job if split)* |
| `git actions autofix` | `gh act pull_request -j autofix` |
| `git actions step flow-coverage` | `gh act pull_request -j lint_and_unit` *(entire job; no step-level targeting)* |

```bash
# run a single job
gh act pull_request -j lint_and_unit

# dry-run to see what would execute without running containers
gh act pull_request -j lint_and_unit --dryrun

# list all jobs in compiled workflows
gh act pull_request --list

# bind-mount the working directory instead of copying (faster, reflects live edits)
gh act pull_request -j lint_and_unit --bind
```

#### 6. Pass secrets and tokens

`git actions` inherits credentials from the OLC setup phase (JIRA, GCloud, GitHub). `gh act`
does not call any auth setup. Inject credentials explicitly:

```bash
# GitHub token (for actions/checkout and API calls)
gh act pull_request -j lint_and_unit -s GITHUB_TOKEN="$(gh auth token)"

# Or use a .secrets file (never commit this):
# .secrets
# GITHUB_TOKEN=ghp_...
# JIRA_TOKEN=...
# GCLOUD_SERVICE_ACCOUNT_KEY=...
gh act pull_request -j lint_and_unit --secret-file .secrets
```

---

### Gaps and discrepancies

The following differences remain after compiling templates and configuring `gh act`. They
are ordered from most to least likely to cause incorrect behaviour.

#### 1. `GITHUB_ACTIONS=true` breaks Khan's local-mode detection (critical)

`git actions` deliberately omits `GITHUB_ACTIONS` from the environment. Khan's own action
scripts (e.g. those in `Khan/actions-utils`) check for the absence of `GITHUB_ACTIONS` to
detect that they are running locally and switch behaviour accordingly — for example,
skipping network calls, relaxing auth requirements, or printing friendlier output.

`gh act` sets `GITHUB_ACTIONS=true` and `ACT=true`. Any Khan action script that branches
on `process.env.GITHUB_ACTIONS` will take the CI code path instead of the local code path
under `gh act`, potentially failing on missing credentials, making unwanted API calls, or
producing CI-specific output that is not useful locally.

**Partial workaround:** `gh act` does not support unsetting env vars, but you can override
with an empty value in `.actrc`:

```
--env GITHUB_ACTIONS=
```

This sets it to an empty string rather than omitting it, which may or may not satisfy the
action's check depending on whether it tests `if (process.env.GITHUB_ACTIONS)` (falsy for
`""`) or `if (process.env.GITHUB_ACTIONS === 'true')` (false for `""`).

#### 2. JIRA and GCloud auth are not set up automatically

`git actions` runs `set-up/set-up.ts` before anything else, which interactively ensures
JIRA auth, GCloud auth, and GitHub auth are all valid. `gh act` does none of this.

Any workflow step that calls the JIRA API, fetches GCloud secrets, or uses GCP service
accounts will fail unless you manually inject those credentials as secrets (see step 6
above).

#### 3. No fuzzy job matching or type aliases

`git actions` accepts partial names (`lint`, `unit`) and type aliases (`prepare`, `pr`,
`test`) that expand to multiple jobs. `gh act` requires an exact job ID via `-j`. You
must know the job ID (visible in `gh act pull_request --list`) and run jobs individually.

There is no single command equivalent to `git actions` (the default, which runs autofix +
lint + unit in sequence).

#### 4. No step-level targeting

`git actions step flow-coverage` finds and runs a single named step across all workflow
templates. `gh act` can only target jobs (`-j`), not individual steps. You must run the
entire containing job and accept that all steps in it execute.

#### 5. `paths:` check steps require accessible remote refs

The compiled `paths:` steps run:

```bash
BASE=${GITHUB_BASE_REF:-HEAD~1}
git diff --name-only refs/remotes/origin/$BASE --relative | grep '...'
```

This requires `refs/remotes/origin/<base>` to exist inside the container. Under `gh act`:

- If you use `--bind`, the container sees your local `.git` directory and its remote refs —
  this works as long as you have fetched the base branch recently.
- If you use copy mode (default), `gh act` copies the workspace into the container without
  the `.git` directory's remote refs. `actions/checkout` would need to run first to fetch
  them, requiring a valid `GITHUB_TOKEN`.
- If the ref lookup fails, `git diff` exits non-zero and the step produces no output,
  leaving `changed` unset, which causes the dependent step's `if:` to evaluate to `false` —
  silently skipping it rather than failing.

**Recommended workaround:** Always use `--bind` (`-b`) when running `gh act` against this
kind of workflow, and ensure you have recently run `git fetch origin`.

#### 6. Docker is required; startup is slower

`git actions` spawns Node.js child processes directly — it starts in under a second and
requires no daemon. `gh act` must pull Docker images (hundreds of MB on first run) and
start containers for each job. Subsequent runs are faster due to image caching, but there
is always container startup overhead.

#### 7. Node.js version is correct but `node_modules` may not be present

`git actions` runs JS actions against the developer's existing `node_modules` in the
workspace. `gh act` runs them inside a Docker container where `node_modules` must be
present (via bind mount or a prior `yarn install`/`npm install` step in the workflow). If
your workflow has a `yarn` setup step, `gh act` will run it inside the container — which is
correct CI behaviour but slower than the local case where `node_modules` already exists.

#### 8. `local: false` and `local_env_flag` are irrelevant (actually an improvement)

These template-only properties are stripped during `make-workflows` compilation. The
compiled `.github/workflows/` YAML does not contain them, so `gh act` never sees them.
Steps that were marked `local: false` (meaning "skip locally, run on GitHub") will execute
under `gh act`, which is the correct CI behaviour. This is a gap relative to `git actions`
(where those steps are skipped) but it is the right behaviour for CI simulation.

#### 9. `bail_if:` is evaluated correctly (improvement over `git actions`)

`git actions` does not evaluate `if:` expressions — all conditions are ignored at runtime.
`gh act` has a full expression interpreter and correctly evaluates the `if:` guards that
`bail_if:` compiles into. Early-exit semantics therefore work properly under `gh act` and
are silently ignored under `git actions`.

### Gap summary

| Gap | Severity | Workaround |
|---|---|---|
| `GITHUB_ACTIONS=true` breaks local-mode detection | **High** | `--env GITHUB_ACTIONS=` (partial) |
| JIRA / GCloud auth not set up | **High** | `--secret-file .secrets` with credentials |
| No fuzzy job matching or type aliases | **Medium** | Use `gh act --list` then `-j <exact-id>` |
| No step-level targeting | **Medium** | Run entire containing job |
| `paths:` remote ref lookup may fail | **Medium** | Use `--bind` + `git fetch origin` |
| Docker required; slower startup | **Low** | Accept the tradeoff |
| `node_modules` must be available in container | **Low** | Use `--bind` |
| `local: false` steps now execute | **Informational** | Expected CI behaviour |
| `bail_if:` `if:` guards now evaluated | **Informational** | Actually more correct |
