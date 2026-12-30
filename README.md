# Tandem

A shared, live record table where a bulk change is written as a program, by a
model or an offline stand-in, and commits only if it still does exactly what you
approved. No real model call has been made yet.

1. You ask for a bulk change. It becomes one JavaScript function,
   `transform(records)`. A model sees the schema, never record values.
2. The function runs in QuickJS-in-WebAssembly. Trusted code computes the diff
   (record, field, old, new).
3. You approve the diff. Other people keep editing meanwhile.
4. At commit, the sequencer runs the same program on current state. Same diff:
   commit. Different: nothing is written and you review the new diff.

## Run

```sh
echo "TANDEM_INTERNAL_TOKEN=$(openssl rand -hex 16)" > .env   # once; git ignores it
docker compose up --build
```

Open http://localhost:8080 (two tabs to see edits sync). `docker compose down`
stops it; add `-v` to reset the data.

Without `ANTHROPIC_API_KEY`, programs come from an **offline fake, not a model**:
it knows "total", "price" (hardware +10%) and "reorder", or you can paste a
`function transform(records)`. To use Claude, export the key in your shell before
`compose up` (not in `.env`). **No real Claude request has been made yet**: the
client is tested only against a local stub. `TANDEM_MODEL` picks the model (default `claude-opus-5-6`, which requires 30-day
data retention on the API account). Requests to current Opus and Sonnet models
opt into server-side refusal fallbacks.

## Layout

| Part | Role |
|---|---|
| `cmd/gateway` | Serves the Next.js UI, speaks WebSocket to browsers, gRPC to the sequencer, calls the model |
| `cmd/sequencer` | The only writer. One mutex covers the commit-time re-run and the append |
| `cmd/runner` | Executes programs. No credentials, no network egress |
| `internal/sandbox` | The QuickJS setup and its limits |
| `internal/commitlog` | DynamoDB and in-memory logs |
| `internal/remote` | The gRPC hop to the runner |
| `proto/tandem.proto` | gRPC services and the log entry format |
| `web` | Next.js UI, built as a static export |

## Guarantees and how they are kept

**No commit changes a value the approver did not see.**

- The diff compares typed values and includes old values, so a concurrent edit to
  a written field changes it, and so does any edit that changes the program's
  result.
- An approval lives on the server, is used once, and is bound to the user, the
  program hash and the diff hash.
- Each log append is conditional on its sequence number. The proposal ID (or the
  client's edit ID) is the transaction ID, rebuilt from the log on restart. After
  any failed or unanswered append the sequencer reads the log before retrying, so
  nothing applies twice.
- A commit is one log entry, capped at 350 KB to fit DynamoDB's 400 KB item limit.
  Larger changes are refused.

**Sandbox.** A fresh instance per run, 64 MB memory limit, 1 s execution limit
with a 3 s hard stop (long built-ins such as `join` over a huge length never
reach the first one), 1 MB output limit, strict decoding of the output. No filesystem, no host functions
of ours. Globals are cut to a short allowlist (no `Date`, `Math.random`, `std`,
`os`, `eval` or function constructors) and source containing the word `import` is
rejected, because dynamic import would reach QuickJS's native modules. Exception
text never leaves the sandbox; callers get a fixed error code.

**Services.** The gateway and sequencer share a token the runner does not have.
Watchers get the whole table once, then only the new log
entries. The browser's identity comes from a signed cookie, never from a message, and the
WebSocket accepts only listed origins.

## Test

```sh
go test ./...                                   # no key, no network needed
go test ./internal/sequencer -run Simulation -v -sim.seeds=500
# DynamoDB paths too:
docker run --rm -d -p 127.0.0.1:8000:8000 amazon/dynamodb-local
DYNAMODB_ENDPOINT=http://127.0.0.1:8000 AWS_ACCESS_KEY_ID=local AWS_SECRET_ACCESS_KEY=local AWS_REGION=us-east-1 go test ./...
# The 500 schedules on DynamoDB Local too (takes several minutes):
DYNAMODB_ENDPOINT=http://127.0.0.1:8000 AWS_ACCESS_KEY_ID=local AWS_SECRET_ACCESS_KEY=local AWS_REGION=us-east-1 go test ./internal/sequencer -run Simulation -v -sim.seeds=500 -sim.dynamoseeds=500
```

The simulation runs random schedules of edits, approvals, retries, restarts and
log faults (failed, unanswered and late writes, a second writer getting in first),
then checks the invariant from the log against what each approver was shown. One
500-schedule run (150 steps each) passed with 5,060 program commits. It also fails
when the commit-time comparison is removed, or ignores old values.

With `DYNAMODB_ENDPOINT` set, the same schedules also run against DynamoDB Local
(10 by default, `-sim.dynamoseeds` for more). The simulation takes one step at a
time, so a second test runs eight clients at once through the real gRPC services
and the sandbox, and checks the same invariant. CI
(`.github/workflows/ci.yml`) runs all of this and builds the UI.

## Experiment: program vs batch tools

`cmd/experiment` gives five computational bulk changes to two kinds of agent and
injects the same human edits while each waits for approval.

```sh
go run ./cmd/experiment -scripted -trials 40          # no model
ANTHROPIC_API_KEY=... go run ./cmd/experiment -trials 5   # real model, costs money
```

**The comparison with a real model has not been run.** The numbers below use a
scripted proposer that is correct by construction. They show what each commit
rule does with a perfect proposal, and say nothing about a model's accuracy or
token use. 200 trials, 2 human edits per approval, seed 1:

| commit rule | correct final state | trials with a stale overwrite | asked to re-approve | should have asked, did not |
|---|---|---|---|---|
| program, re-run at commit | 200/200 | 0 | 140 | 0 |
| batch tools, blind apply | 90/200 | 55 | 0 | 140 |
| batch tools, old-value check | 115/200 | 0 | 55 | 85 |

The old-value check never overwrites an edit, but it misses edits to a value the
change was computed **from** (someone changes `qty` while a new `total` waits).
The injected edits are aimed mostly at fields each task depends on, so these rates
are higher than random editing would give.

The first row is 100% by construction here. With a real model, a wrong program
is wrong at commit too.

## Limits and not built

- One workspace, 24 seeded records, a fixed schema. Programs change values; they
  cannot add or remove records.
- Login is development-only: the cookie tells browsers apart, nothing more.
- Pending approvals are in memory. A sequencer restart means approving again.
- One sequencer. A second one cannot corrupt the log, but there is no failover.
- Every edit waits while a commit re-runs its program (at worst a few seconds).
- gRPC is plaintext on the private network. No rate limit on model calls.
- Not deployed to AWS; only DynamoDB Local has been used. No S3.
- `npm audit` reports two advisories in Next.js's bundled build tooling; the
  running services include no Node.
