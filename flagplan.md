# flagplan.md — Making olc's configuration surface area visible via ff/v4

## Background

The `ff/v4` library is designed so that `olc -h` reveals the complete configuration
surface area of the program. Every knob that affects behaviour should be a registered
flag; ff then knows how to parse it from CLI args, environment variables, and config
files, and knows how to describe it in `-h` output.

`olc` was not built with this philosophy. Configuration is scattered across:

- Registered `ff` flags (the minority)
- `config.Load()` — reads ~20 keys from git config via `git config --get`
- `branch.<name>.stackParent` and `branch.review-parent-default` — per-branch git config
  read by `pkg/git` directly, bypassing `config.Load`
- `GIT_WORKON_PREFIX` environment variable — honoured by `commitment` and `workon` but
  not declared as an `ff` env var
- `kaclone.protect-master` — read by `reviewbranch` to decide whether to enforce
  deploy-branch protection

This document covers: (1) how to add a git config parser to ff/v4, (2) which git config
values currently gate interactive prompts and therefore require careful flag semantics,
and (3) how those flags should interact with `--yes`.

---

## Part 1: ff/v4 git config parser — feasibility

### How ff/v4 parsers work

The entire parser contract is one function type:

```go
// options.go
type ConfigFileParseFunc func(r io.Reader, set func(name, value string) error) error
```

A parser receives an open `io.Reader` over the config file and a `set(name, value)`
callback. It calls `set` for each key-value pair it finds. The ff framework handles flag
matching, priority (CLI arg > env var > config file > default), and type conversion
from string to the flag's concrete type.

Registration is one line at parse time:

```go
ff.Parse(fs, os.Args[1:],
    ff.WithConfigFile(gitConfigPath),
    ff.WithConfigFileParser(gitcfg.Parser),
    ff.WithEnvVarPrefix("OLC"),
)
```

Four parsers already exist in the repo (JSON, TOML, YAML, `.env`) and follow the same
pattern: decode the format into a `map[string]any`, then walk it calling `set`.

### Implementation sketch

`go-git`'s `plumbing/format/config` package parses git config natively into structured
sections with subsections and options. A parser built on it would look like:

```go
// pkg/gitcfg/gitcfg.go
package gitcfg

import (
    "io"
    "strings"

    gogitcfg "github.com/go-git/go-git/v5/plumbing/format/config"
)

// flagNames maps "section[.subsection].key" git config paths to registered ff flag names.
// Only keys that correspond to declared flags need an entry.
var flagNames = map[string]string{
    // global olc flags (root flagset)
    "ka.olc.noJira":                          "no-jira",

    // pr flags
    "ka.pr.draftAsDefault":                   "draft",
    "ka.pr.pushFirst":                         "push-first",   // proposed flag
    "ka.pr.browse":                            "browse",       // proposed flag
    "ka.pr.allowRemotesAsBase":               "allow-remotes-as-base",  // proposed flag

    // land flags
    "ka.land.mergeBaseIntoChildren":           "merge-base-into-children",  // proposed flag

    // workon / commitment flags
    "ka.olc.workonPrefix":                     "prefix",

    // dirty-tree guard flags (per-command)
    "ka.olc.abortOnDirtyGit":                 "on-dirty-git",          // proposed flag
    "ka.olc.abortOnUntrackedFiles":           "on-untracked-files",    // proposed flag
    "ka.olc.abortOnBehindUpstream":           "on-behind-upstream",    // proposed flag

    // jira flags
    "ka.olc.preferredJiraProjectKey":         "jira-project",    // proposed flag
    "ka.olc.storyPointsField":               "story-points-field", // proposed flag

    // misc
    "ka.olc.quiet":                           "quiet",           // proposed flag
    "ka.olc.smartJiraSkipping":              "smart-jira-skip", // proposed flag
    "ka.olc.warnBeforeUpdatingGitHubMessage": "warn-before-github-update", // proposed flag
}

func Parser(r io.Reader, set func(name, value string) error) error {
    cfg := gogitcfg.New()
    if _, err := cfg.ReadFrom(r); err != nil {
        return err
    }
    for _, section := range cfg.Sections {
        for _, sub := range section.Subsections {
            for _, opt := range sub.Options {
                key := section.Name + "." + sub.Name + "." + opt.Key
                if flagName, ok := flagNames[strings.ToLower(key)]; ok {
                    if err := set(flagName, opt.Value); err != nil {
                        return err
                    }
                }
            }
        }
        for _, opt := range section.Options {
            key := section.Name + "." + opt.Key
            if flagName, ok := flagNames[strings.ToLower(key)]; ok {
                if err := set(flagName, opt.Value); err != nil {
                    return err
                }
            }
        }
    }
    return nil
}
```

The git config file path must be discovered at parse time:

```go
repoRoot, err := gitpkg.RepoRoot()
gitConfigPath := filepath.Join(repoRoot, ".git", "config")
// plus optionally the global config at ~/.gitconfig
```

---

## Part 2: Values that gate interactive prompts

These are the git config keys whose current values determine whether the user sees
a confirmation prompt, sees a warning, or the action is taken silently. They are the
most important to reason about carefully when converting to flags, because their flag
form must interact correctly with `--yes`.

### 2.1 `ka.land.mergeBaseIntoChildren` — ANAOptions (always / ask / never)

**Default:** `ask`

**What it gates:** After a stacked PR lands, olc reparents child PRs to the grandparent
branch. Whether it also merges the new base into each child's head branch is controlled
by this setting:

```go
switch olcCfg.LandMergeBaseIntoChildren {
case config.ANAAlways:
    shouldMerge = true
case config.ANANever:
    // skip silently
default: // ANAAsk
    shouldMerge = cfg.Confirm("Merge <base> into PR #N's branch?", true)
}
```

The confirm has `defaultYes=true`, so `--yes` currently approves it.

**Proposed flag:** `--merge-base-into-children=always|ask|never` on `land`, registered as
`StringVar`, defaulting to `ask` (matching git config default).

**`--yes` interaction:**
- `never` → always skip, no prompt, `--yes` irrelevant.
- `always` → always merge, no prompt, `--yes` irrelevant.
- `ask` + `--yes` → currently approves (defaultYes=true). This is the correct behaviour:
  the user said "yes to everything" and this prompt defaults to yes, so merging is the
  right outcome.
- No change needed here: the `ask` + `--yes` combination is already coherent.

**Implementation note:** `StringVar` with an enum of `always`/`ask`/`never` means ff will
accept any string. Add validation in `exec` mirroring what `config.Load` does today.

---

### 2.2 `ka.olc.abortOnDirtyGit` — AWNAOptions (always / warn / never / ask)

**Default:** `warn`

**What it gates:** The dirty working-tree guard run before branch switches. The
`GuardCleanWorkingTree` function in `pkg/git` interprets this value:

- `always` → proceed silently regardless of dirty state
- `never` → abort with an error if dirty (no prompt)
- `warn` → print a warning and proceed
- `ask` → call `cfg.Confirm("Proceed with uncommitted changes?", false)`

The confirm has `defaultYes=false`, so `--yes` currently **silently denies** it
(proceeds with "no", i.e. aborts). This is a bug.

**Where it is used:**
- `workon` — reads `olcCfg.AbortOnDirtyGit` correctly
- `deploy-branch` — hardcodes `config.AWNAAsk`, ignoring the git config value entirely
- `review-branch` — hardcodes `config.AWNAAsk`, same bug as `deploy-branch`

**Proposed flag:** `--on-dirty-git=always|warn|never|ask` on the root flagset (so all
branch-switching commands inherit it), with `warn` as the default.

**`--yes` interaction:** This is the most important case to get right.

The prompt is `cfg.Confirm("Proceed with uncommitted changes?", false)`. With
`defaultYes=false`, `--yes` causes a silent abort — the user asked for non-interactive
operation but the command quietly stops without doing anything or explaining why.

The correct behaviour when `--yes` is set and `on-dirty-git=ask` is to **error** rather
than silently abort, mirroring what we just did for `pr`'s existing-PR prompt:

```go
case config.AWNAAsk:
    if cfg.Yes {
        return errors.New(
            "working tree has uncommitted changes — pass --on-dirty-git=always to proceed " +
            "or --on-dirty-git=never to abort without this error",
        )
    }
    if !cfg.Confirm("Proceed with uncommitted changes?", false) {
        return errors.New("aborted: uncommitted changes")
    }
```

This forces the user to be explicit in scripts: they must choose `always` (proceed) or
`never` (abort cleanly), not rely on `--yes` to silently pick one for them.

---

### 2.3 `ka.olc.abortOnUntrackedFiles` — AWNAOptions (always / warn / never / ask)

**Default:** `warn`

**What it gates:** Same `GuardCleanWorkingTree` function, but checks only for untracked
files separately. The semantic is identical to `abortOnDirtyGit`.

**Proposed flag:** `--on-untracked-files=always|warn|never|ask` on root flagset.

**`--yes` interaction:** Same as `abortOnDirtyGit` — when set to `ask`, `--yes` must
error rather than silently abort.

---

### 2.4 `ka.olc.abortOnBehindUpstream` — AWNAOptions (always / warn / never / ask)

**Default:** `warn`

**What it gates:** Whether the command proceeds when the local branch is behind its
upstream. The pattern is:

- `always` → always pull/proceed
- `never` → abort
- `warn` → print warning, proceed
- `ask` → `cfg.Confirm("Branch is behind upstream. Proceed?", false)`

**Proposed flag:** `--on-behind-upstream=always|warn|never|ask` on root flagset.

**`--yes` interaction:** Same pattern — `ask` + `--yes` must error, not silently abort.

---

### 2.5 `ka.pr.pushFirst` — ANAOptions (always / ask / never)

**Default:** `ask`

**What it gates:** Whether `olc pr` pushes the branch before creating the PR. Currently
the flag `--no-push` is a boolean that overrides to `never`. The git config adds
`always` and `ask` semantics that the flag cannot express.

```go
// current behaviour implied by the code:
if !cfg.NoPush {
    // push unconditionally (equivalent to "always")
}
```

The git config `ka.pr.pushFirst` is loaded but the push logic in the current Go code
does not consult it — it only checks `cfg.NoPush`. This is a divergence from the
TypeScript original.

**Proposed flag:** Replace `--no-push` with `--push=always|ask|never`, defaulting to
the git config value (which defaults to `ask`). Keep `--no-push` as a deprecated alias
for `--push=never` to avoid breaking existing scripts.

**`--yes` interaction:** `ask` + `--yes` → push. The push prompt would have
`defaultYes=true` (the normal workflow always pushes), so `--yes` approves it correctly.
No error needed.

---

### 2.6 `ka.pr.browse` — ANAOptions (always / ask / never)

**Default:** `ask`

**What it gates:** Whether `olc pr` opens the newly created PR in a browser after
creation. `ask` means prompt; `always` and `never` skip the prompt.

Currently, `olc pr` does not prompt for this at all in the Go implementation — the PR
URL is printed but the browser is never opened automatically. This is a gap versus the
TypeScript original that should be filled when adding the flag.

**Proposed flag:** `--browse=always|ask|never` on `pr`, defaulting to `ask`.

**`--yes` interaction:** The prompt would have `defaultYes=true` (browsing after creating
a PR is the expected interactive behaviour). `--yes` approves it. No special handling
needed.

---

### 2.7 `ka.olc.warnBeforeUpdatingGitHubMessage` — bool

**Default:** `false`

**What it gates:** When true, before updating a PR's title or body, prompts the user to
confirm. This is a safety net for organisations where PR descriptions are used as a
source of truth and accidental overwrites are costly.

**Proposed flag:** `--warn-before-github-update` bool on root flagset (affects `pr`
and any other command that modifies PR descriptions).

**`--yes` interaction:** The confirm prompt for this would logically have
`defaultYes=false` (the point of the warning is to catch accidental overwrites). When
`--yes` is passed, the same rule applies as for the existing-PR prompt in `pr`: **error
rather than silently deny**.

```go
if olcCfg.WarnBeforeUpdatingGitHubMessage {
    if cfg.Yes {
        return errors.New(
            "ka.olc.warnBeforeUpdatingGitHubMessage is set — pass --no-warn-before-github-update " +
            "to update the PR description non-interactively",
        )
    }
    if !cfg.Confirm("Update PR title/body on GitHub?", false) {
        return nil
    }
}
```

---

### 2.8 `ka.olc.quiet` — bool

**Default:** `false`

**What it gates:** Not a prompt gate — suppresses informational output. No interaction
with `--yes`.

**Proposed flag:** `--quiet` / `-q` on root flagset. Note: `-q` is currently taken by
`queue`'s `--queue` flag. Either use long-form only or reassign the short flag.

---

### 2.9 `ka.pr.draftAsDefault` — bool

**What it gates:** No prompt — sets `cfg.Draft = cfg.Draft || olcCfg.PRDraft` before
PR creation. Already partially wired (the Go code ORs it with the `--draft` flag).
Not a prompt gate; already works correctly.

**Proposed flag:** Already covered by `--draft`. No additional flag needed; the git
config value is a persistent default for the flag.

---

## Part 3: Per-branch git config keys

These are read by `pkg/git` directly, not by `config.Load()`, and are never mentioned
in `olc -h`.

### `branch.<name>.stackParent`

Set by `olc restack` to record the parent branch of a stack. Read back by
`olc pr` (via `gitpkg.GetStackParent`) to determine the base branch for a PR, and by
`olc restack` to discover the stack topology when GitHub is unavailable.

This is fundamentally per-branch metadata, not a user preference. It is not appropriate
to model as an ff flag. It should remain git config but be documented in help text as
a side-effect of `restack`.

### `branch.review-parent-default`

Read by `review-branch` as a fallback parent when `--parent` is not provided. A global
preference for which deploy branch to default to.

**Proposed flag:** `--parent` already exists on `review-branch`. The git config fallback
is the right UX — users set it once, it works silently. Document it in `--parent`'s
flag description rather than exposing it as a separate flag.

### `kaclone.protect-master`

Read by `review-branch` to enforce that review branches must be based on a deploy branch,
not directly on main/master. This is an organisational policy, not a user preference.

Not appropriate as an ff flag. Document it in `review-branch`'s long help.

---

## Part 4: Summary table

| git config key | Current exposure | Interactive prompt gated | Proposed flag | `--yes` rule |
|---|---|---|---|---|
| `ka.land.mergeBaseIntoChildren` | help text only | `Confirm("Merge <base> into PR #N?", true)` | `--merge-base-into-children=always\|ask\|never` | `ask`+`--yes` → approve (defaultYes=true) ✓ |
| `ka.olc.abortOnDirtyGit` | help text only | `Confirm("Proceed with uncommitted changes?", false)` | `--on-dirty-git=always\|warn\|never\|ask` | `ask`+`--yes` → **error** |
| `ka.olc.abortOnUntrackedFiles` | help text only | same as above | `--on-untracked-files=always\|warn\|never\|ask` | `ask`+`--yes` → **error** |
| `ka.olc.abortOnBehindUpstream` | help text only | `Confirm("Branch is behind. Proceed?", false)` | `--on-behind-upstream=always\|warn\|never\|ask` | `ask`+`--yes` → **error** |
| `ka.pr.pushFirst` | partially wired | (push is unconditional today) | `--push=always\|ask\|never` (replaces `--no-push`) | `ask`+`--yes` → approve (defaultYes=true) |
| `ka.pr.browse` | not implemented | (browser open not implemented yet) | `--browse=always\|ask\|never` | `ask`+`--yes` → approve (defaultYes=true) |
| `ka.olc.warnBeforeUpdatingGitHubMessage` | not visible | `Confirm("Update PR description?", false)` | `--warn-before-github-update` bool | set+`--yes` → **error** |
| `ka.olc.noJira` | `--no-jira` flag ✓ | none | already a flag | n/a |
| `ka.pr.draftAsDefault` | ORed with `--draft` ✓ | none | already covered | n/a |
| `ka.olc.workonPrefix` | `--prefix` on workon | none | already a flag | n/a |
| `ka.olc.quiet` | not exposed | none | `--quiet` on root | n/a |
| `ka.olc.preferredJiraProjectKey` | help text only | none | `--jira-project` on root | n/a |
| `ka.olc.storyPointsField` | help text only | none | `--story-points-field` on root | n/a |
| `ka.olc.smartJiraSkipping` | not exposed | none | `--smart-jira-skip` on root | n/a |
| `ka.land.ignoreBotComments` | not exposed | none | `--ignore-bot-comments` on land | n/a |
| `ka.jiraTool.alwaysVerify` | not exposed | none | `--always-verify` on jira | n/a |
| `branch.<name>.stackParent` | mentioned in restack help | none | stay as git config | n/a |
| `branch.review-parent-default` | mentioned in review-branch help | none | document in `--parent` description | n/a |
| `kaclone.protect-master` | mentioned in review-branch help | none | document in long help | n/a |

---

## Part 5: The general rule for `--yes` and prompt-gating config

Every `cfg.Confirm(prompt, defaultYes)` call in the codebase falls into one of two
categories:

**Category A — defaultYes=true.** The action is the natural outcome; the prompt is a
courtesy. `--yes` approving it is correct and expected. No special handling needed.

**Category B — defaultYes=false.** The action is potentially destructive or irreversible;
the prompt is a safety gate. `--yes` silently denying it (returning false) is always
wrong — the user gets no feedback and the command silently does nothing.

The rule to apply uniformly across the codebase for Category B prompts:

```go
// Instead of:
if !cfg.Confirm("Dangerous action?", false) {
    return nil  // silent denial — wrong
}

// Use:
if cfg.Yes {
    return errors.New(
        "this action requires explicit confirmation — omit --yes and confirm interactively, " +
        "or use --<relevant-flag> to express your intent",
    )
}
if !cfg.Confirm("Dangerous action?", false) {
    return nil
}
```

The `--yes` flag documents its own semantics in root.go:

```
"auto-accept all confirmation prompts (uses the default answer)"
```

This is honest but insufficient. The real contract is: `--yes` is safe only when all
prompts that stand between you and the outcome have `defaultYes=true`. For scripting
where some prompts have `defaultYes=false`, the correct solution is always a dedicated
flag (`--force`, `--update`, `--merge-base-into-children=always`, etc.) that makes the
intent explicit, not `--yes`.

---

## Part 6: Implementation order

1. **Fix all Category B prompts** to error on `--yes` instead of silently denying.
   Affects: `abortOnDirtyGit=ask`, `abortOnUntrackedFiles=ask`,
   `abortOnBehindUpstream=ask`, `warnBeforeUpdatingGitHubMessage`. The `pr` existing-PR
   prompt is already fixed.

2. **Fix `deploy-branch` and `review-branch`** to read `olcCfg.AbortOnDirtyGit` instead
   of hardcoding `AWNAAsk`. They currently ignore the git config value.

3. **Register the prompt-gating values as flags** (`--on-dirty-git`,
   `--on-untracked-files`, `--on-behind-upstream`, `--merge-base-into-children`) on
   their respective flagsets. These are the most important to expose because they are
   the values users most often need to override in scripts.

4. **Register the remaining non-prompt config values as flags** (`--quiet`,
   `--jira-project`, `--story-points-field`, etc.) on the root flagset.

5. **Implement the git config parser** (`pkg/gitcfg/gitcfg.go`) using go-git and the
   translation table, and wire it into each command's `ff.Parse` call alongside
   `ff.WithEnvVarPrefix("OLC")`.

6. **Document per-branch git config keys** (`branch.<name>.stackParent`,
   `branch.review-parent-default`, `kaclone.protect-master`) in the relevant command
   long help strings, since they are not appropriate as flags.
