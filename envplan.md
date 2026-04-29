# Environment Variable Gap Analysis and Remediation Plan

## Summary

The TypeScript original (`our-lovely-cli`) and the Go port (`olc`) differ in how they
expose and name environment variables. There are two categories of remaining work:

1. **Missing ff/v4 registration** — several env vars are read with bare `os.Getenv` and
   therefore bypass ff's priority stack (CLI flag > env var > git config > default) and
   don't appear in `olc -h` output.
2. **Feature gaps** — two TypeScript capabilities (`olc setup`, gcloud GCS auth) have no
   equivalent in olc at all.

> **Resolved:** JIRA credential env var names are now aligned with the TypeScript tool.
> olc reads `ATLASSIAN_HOST`, `ATLASSIAN_API_USER`, and `ATLASSIAN_API_TOKEN` —
> matching the TypeScript implementation exactly.

---

## 1. JIRA credential env vars — ✅ resolved

The Go port previously used shorter names (`ATLASSIAN_URL`, `ATLASSIAN_USER`,
`ATLASSIAN_TOKEN`) that did not match the TypeScript tool. These have been renamed in
`pkg/jira/client.go` to match:

| Purpose          | TypeScript name        | olc (Go) name          |
|------------------|------------------------|------------------------|
| JIRA host URL    | `ATLASSIAN_HOST`       | `ATLASSIAN_HOST`       |
| JIRA user email  | `ATLASSIAN_API_USER`   | `ATLASSIAN_API_USER`   |
| JIRA API token   | `ATLASSIAN_API_TOKEN`  | `ATLASSIAN_API_TOKEN`  |

Remaining work — register as root ff/v4 flags so they appear in `olc -h` and can be
set via `OLC_ATLASSIAN_HOST` / `OLC_ATLASSIAN_API_USER` / `OLC_ATLASSIAN_API_TOKEN`:

**Add to `root.Config`:**

```go
AtlassianHost  string // --atlassian-host  (ATLASSIAN_HOST)
AtlassianUser  string // --atlassian-user  (ATLASSIAN_API_USER)
AtlassianToken string // --atlassian-token (ATLASSIAN_API_TOKEN)
```

**Register in `root.New()`:**

```go
cfg.Flags.StringVar(&cfg.AtlassianHost, 0, "atlassian-host", "",
    "JIRA instance base URL (env: ATLASSIAN_HOST)")
cfg.Flags.StringVar(&cfg.AtlassianUser, 0, "atlassian-user", "",
    "JIRA account email (env: ATLASSIAN_API_USER)")
cfg.Flags.StringVar(&cfg.AtlassianToken, 0, "atlassian-token", "",
    "JIRA API token (env: ATLASSIAN_API_TOKEN)")
```

With `ff.WithEnvVarPrefix("OLC")` already in place, ff will automatically read
`OLC_ATLASSIAN_HOST`, `OLC_ATLASSIAN_USER`, `OLC_ATLASSIAN_TOKEN` from the environment
and route them into the registered flags.

**Thread root flag values into the JIRA client** — change `jirapkg.Connect` to accept
an optional override `*Config` so that CLI flag values take highest priority without
mutating the process environment. Priority chain:

```
--atlassian-host flag  (highest)
OLC_ATLASSIAN_HOST env
ATLASSIAN_HOST env
~/.config/jira file
(no value → error)
```

---

## 2. GitHub auth — `GITHUB_PERSONAL_TOKEN` not honoured

### Current state

The TypeScript tool stored a GitHub token in `~/.config/github` and accepted a
`GITHUB_PERSONAL_TOKEN` env var override. olc delegates entirely to the `gh` CLI via
`go-gh` (`gh auth login`). `GITHUB_PERSONAL_TOKEN` is silently ignored.

`go-gh` natively reads the standard `GITHUB_TOKEN` (and `GH_TOKEN`) env vars, so CI
pipelines using those names work without any changes.

### Plan

No code change is needed: `GITHUB_TOKEN` / `GH_TOKEN` already work via `go-gh`.

**Documentation change only** — update README.md Authentication section to note:
- `GITHUB_TOKEN` / `GH_TOKEN` work in CI (read by `go-gh`).
- `GITHUB_PERSONAL_TOKEN` from the TypeScript tool is **not** recognised; use
  `GITHUB_TOKEN` instead.

---

## 3. `GIT_WORKON_PREFIX` — raw `os.Getenv` in commitment.go

### Current state

`cmd/commitment/commitment.go:152` reads `GIT_WORKON_PREFIX` with a bare `os.Getenv`
call as the default branch prefix for JIRA key extraction. This:

- Bypasses ff's priority stack entirely.
- Does not appear in `olc commitment -h`.
- Is undocumented except in the README's `commitment` section.
- Is superseded by `ka.olc.workonPrefix` git config (read by the `workon` command) and
  the ff-registered `--prefix` / `OLC_PREFIX` flag on the `workon` command.

### Plan

**Step 1 — Register `--workon-prefix` on the `commitment` command FlagSet.**

Add to `commitment.Config`:

```go
WorkonPrefix string // --workon-prefix (ka.olc.workonPrefix / GIT_WORKON_PREFIX)
```

Register in `commitment.New()`:

```go
cfg.Flags.StringVar(&cfg.WorkonPrefix, 0, "workon-prefix", "feature/",
    "branch prefix used when extracting a JIRA key from the current branch "+
    "(ka.olc.workonPrefix; env: OLC_WORKON_PREFIX)")
```

Add `ka.olc.workonprefix → workon-prefix` to `pkg/gitcfg/gitcfg.go`'s `flagNames` map
(currently only mapped to `prefix` for the `workon` command).

**Step 2 — Remove the `workonPrefix()` helper function** from commitment.go and replace
the call site with `cfg.WorkonPrefix`.

**Step 3 — Keep `GIT_WORKON_PREFIX` working as a compatibility alias** during a
transition period. After the flag is registered, `OLC_WORKON_PREFIX` will be the
canonical env var. Document the rename in the README.

---

## 4. `OLC_*` prefix — document in help output

### Current state

`cmd/cmd.go:83` enables `ff.WithEnvVarPrefix("OLC")`, which automatically maps every
registered ff flag to an `OLC_<FLAG_NAME>` env var. This is a significant capability
improvement over the TypeScript tool (which had no such mapping), but it is:

- Not mentioned anywhere in `olc -h` or `olc --help`.
- Not documented in README.md.

### Plan

**Step 1 — Add to root command `LongHelp` in `root.New()`:**

```
Every flag can also be set via an OLC_<FLAG> environment variable, where
the flag name is uppercased and dashes replaced with underscores.
Examples: OLC_NO_JIRA=true, OLC_PUSH_FIRST=always, OLC_JIRA_PROJECT=PROJ.
Environment variables are overridden by explicit CLI flags.
```

**Step 2 — Add an "Environment variables" section to README.md** listing the env-var
equivalents of the most commonly overridden flags.

---

## 5. `SKIP_GCLOUD` / gcloud setup — unimplemented feature gap

### Context

The TypeScript `olc setup` command ran three setup steps in series:

1. **GitHub auth** — stored a personal token in `~/.config/github`.
2. **JIRA auth** — stored credentials in `~/.config/jira`.
3. **gcloud auth** — ran `gcloud auth application-default login` to create
   `~/.config/gcloud/application_default_credentials.json`, required for uploading
   images to Google Cloud Storage when attaching screenshots to pull requests.

`SKIP_GCLOUD=true` suppressed step 3 (useful in CI where gcloud is pre-configured).

### What olc does

olc has no `setup` command and no gcloud integration. The PR command does not support
image attachment to pull requests. There is no equivalent of `SKIP_GCLOUD`.

### Plan

Document as a known feature gap in README.md (see below). No code change planned until
GCS image-attachment is implemented.

If/when GCS upload is implemented:
- Register `--gcs-credentials-file` (or equivalent) as an ff/v4 flag on the `pr`
  command.
- The `OLC_GCS_CREDENTIALS_FILE` env var would then work automatically via the prefix.
- `SKIP_GCLOUD` would not be ported; the absence of a credentials file would simply
  mean "no image upload" rather than a hard failure.

---

## Full env var inventory

| Env var                    | Status                                   | Notes |
|----------------------------|------------------------------------------|-------|
| `OLC_*`                    | Auto-mapped from all registered flags    | ff/v4 built-in |
| `ATLASSIAN_HOST`           | Read by `pkg/jira/client.go`             | Matches TypeScript |
| `ATLASSIAN_API_USER`       | Read by `pkg/jira/client.go`             | Matches TypeScript |
| `ATLASSIAN_API_TOKEN`      | Read by `pkg/jira/client.go`             | Matches TypeScript |
| `GITHUB_TOKEN` / `GH_TOKEN`| Read by `go-gh` (unchanged)              | CI standard |
| `GITHUB_PERSONAL_TOKEN`    | **Not read** — use `GITHUB_TOKEN`        | TypeScript only |
| `GIT_WORKON_PREFIX`        | Deprecated; replaced by `OLC_WORKON_PREFIX` | Compat alias during transition |
| `OLC_DEBUG`                | **Not applicable** (binary is compiled)  | TypeScript only |
| `SKIP_GCLOUD`              | **Not applicable** (no gcloud setup)     | TypeScript only; see §5 |

---

## Implementation order

| Priority | Work item | Effort |
|----------|-----------|--------|
| P0 | Document `GITHUB_TOKEN` and `GITHUB_PERSONAL_TOKEN` migration in README | Tiny |
| P1 | Register `--atlassian-host/user/token` as root ff/v4 flags | Medium — new fields in root.Config, gitcfg mapping, threading into jira client |
| P1 | Register `--workon-prefix` on `commitment` command; remove bare `os.Getenv` | Small |
| P1 | Document `OLC_*` env prefix in `olc -h` LongHelp and README | Tiny |
| P2 | Add gcloud / GCS image upload as missing feature in README | Tiny |
| P3 | Thread root JIRA flags through to jira client (clean architecture) | Medium |
