# Grant Review Agent

A Go portfolio project that turns synthetic grant application packets into evidence-backed briefs for human review. It checks one fictional requirement: an application must include a signed budget, and conflicting signature records need review. A first pass assesses the budget. A second pass checks the finding against an independent confirmation record. A reviewer can approve or return the exact brief for revision.

## Two Go programs

There are two separate command entrypoints under `cmd/`:

- `cmd/grant-review` is the original local CLI. It runs `draft` and `decide` directly and writes artifacts to local files.
- `cmd/grant-reviewd` is the durable workflow service. Run it as `api` to serve HTTP endpoints or as `worker` to process Postgres-backed review jobs. Docker Compose starts two instances of this same program—one in each mode—alongside Postgres.

The CLI and durable service reuse the same agent implementation in `internal/review`; they differ in how cases, jobs, briefs, and decisions are submitted and persisted. Use the CLI sections below for the file-based demo, or [Run the durable workflow locally](#run-the-durable-workflow-locally) for the API, worker, and Postgres setup.

## Run the demo

Use Go 1.25 or later. The scripted demo needs no API key. The first build downloads the Eino dependencies.

```sh
go test ./...
go run ./cmd/grant-review draft -input fixtures/disputed.json
```

The command prints a brief path and SHA-256 hash. Open the JSON brief and compare `draft` with `verified`. In the disputed case, the budget appears signed and the confirmation disputes the signature, so the verified finding becomes `uncertain`. Record a decision using the path and hash printed by the command.

```sh
go run ./cmd/grant-review decide -brief runs/<hash>.brief.json -sha256 <hash> -reviewer demo -action revise
```

Replace both instances of `<hash>` before running the command. Use `approve` to record approval of a brief for internal use. A decision records the exact bytes reviewed. Run the demo on a filesystem that supports hard links, such as NTFS, APFS, or ext4. A revision request records a decision. To generate a revised brief in this version, edit the synthetic packet and run `draft` again.

## Use a live model

Set `OPENAI_API_KEY` in your shell and pass a Chat Completions model ID that supports tool calling.

```sh
go run ./cmd/grant-review draft -input fixtures/disputed.json -model YOUR_MODEL_ID
```

Live mode sends case excerpts to the OpenAI API and may incur usage charges. Use the supplied synthetic packets. The Eino OpenAI adapter posts the message history and tool schema to Chat Completions. The API returns either tool requests or a finding. Eino executes the registered local tool, attaches its result to the matching call ID, and invokes the adapter again. Each pass has a 45-second deadline, an Eino graph step limit, and a budget of five lookups. Go checks that every cited source was retrieved within that pass.

## Who calls OpenAI?

```mermaid
sequenceDiagram
    participant G as CLI or durable worker
    participant E as Eino agent
    participant O as OpenAI API
    participant L as Local lookup
    G->>E: Start a review pass
    E->>O: Send messages and lookup schema through the adapter
    O-->>E: Return lookup request and call ID
    E->>L: Run the registered Go function
    L-->>E: Return case evidence
    E->>O: Send evidence with the matching call ID
    O-->>E: Return finding
    E-->>G: Return final message for validation and persistence
```

[Eino](https://github.com/cloudwego/eino) is the Go agent framework. Its ReAct agent manages the model and tool loop. The Eino OpenAI chat model adapter makes the HTTP requests. The OpenAI API authenticates those requests, runs model inference, and returns text or tool-call data. The `lookup` function runs in the local Go process and can only access its current packet. Human review is handled by the CLI in file-based mode or by the HTTP API in durable mode. Scripted mode runs the same Eino agent with a deterministic in-process model.

## Evaluate it

Python 3.10+ runs the Go binary over the labeled fixtures. On Windows, build with `-o grant-review.exe` and pass that executable to `python evaluate.py`.

```sh
go build -o grant-review ./cmd/grant-review
python3 evaluate.py ./grant-review
```

In scripted mode the expected result is **3/4 draft and 4/4 verified**. The draft reads the budget and the verifier also reads confirmation, so this measures the example workflow and the effect of additional evidence. To measure whether an extra model pass adds value, run an equal-evidence single-pass baseline, use a held-out case set, and compare finding quality, citation support, latency, and cost. Pass `--model YOUR_MODEL_ID` to exercise live mode with these fixtures.

## Run the durable workflow locally

The CLI above is still useful for a fast demo. For an API-backed workflow, Docker Compose starts PostgreSQL, an HTTP API, and a separate worker. Jobs, case versions, brief hashes, errors, and reviewer decisions survive process/container restarts in a named Postgres volume. The worker claims jobs with a lease; interrupted jobs become eligible for retry after the lease expires.

```sh
docker compose up --build -d
curl -sS http://localhost:8080/healthz
```

Submit a new synthetic case. Case IDs are unique, so change the example ID when you repeat the request.

```sh
case_id="demo-$(date +%s)"
curl -sS -X POST http://localhost:8080/v1/cases \
  -H 'Content-Type: application/json' \
  -d "{\"id\":\"$case_id\",\"documents\":{\"budget\":\"Budget total: 20000 units. Signature: present.\",\"confirmation\":\"Signature: disputed. Finance office received a conflicting copy.\"}}"
```

Poll `GET /v1/cases/{id}` until the status is `awaiting_review`. Inspect the `brief` and copy `brief_hash` from the response, then record a reviewer decision:

```sh
curl -sS "http://localhost:8080/v1/cases/$case_id"
curl -sS -X POST "http://localhost:8080/v1/cases/$case_id/decision" \
  -H 'Content-Type: application/json' \
  -d '{"brief_hash":"PASTE_BRIEF_HASH","reviewer":"demo","action":"revise"}'
```

After a `revise` decision, submit the corrected packet to `PUT /v1/cases/{id}/revision`. The packet `id` must match the case ID. It creates a new version and durable job; earlier decisions remain in the database.

```sh
curl -sS -X PUT "http://localhost:8080/v1/cases/$case_id/revision" \
  -H 'Content-Type: application/json' \
  -d "{\"id\":\"$case_id\",\"documents\":{\"budget\":\"Budget total: 20000 units. Signature: present.\",\"confirmation\":\"Finance office confirms the signature.\"}}"
```

The default worker uses the deterministic scripted model. To use a live tool-calling model, export `MODEL` and `OPENAI_API_KEY` before starting/recreating the worker. Live requests may incur charges.

```sh
export MODEL=YOUR_MODEL_ID
export OPENAI_API_KEY=YOUR_API_KEY
docker compose up --build -d worker
```

Useful operations:

```sh
docker compose logs -f api worker
docker compose ps
docker compose down                 # keeps the Postgres volume
docker compose down -v              # removes persisted local workflow data
```

This Compose setup is for local development with synthetic packets; the API is bound to localhost and has no authentication. Do not expose it publicly or submit real applicant data. A hosted deployment needs authenticated reviewer identities and case authorization, TLS, managed secrets, backup/retention policy, and monitoring. Job processing is at-least-once: a worker crash during model inference can cause that attempt to run again after its lease expires.

## Learn the system by changing it

1. **Inference and context.** Read `internal/review/model.go` and trace one call to `Next`. Inference is the model generating an output from the messages you send. Add a fixture where the budget wording changes and see how the scripted and live models behave.
2. **Tool calling and retrieval.** Read `internal/review/agent.go`. The model requests a lookup and Go executes it against the current packet. Add an allowable source and a scenario that requires it. Check whether the output cites sources that actually support the conclusion.
3. **Human review.** Read `cmd/grant-review/main.go`. Change a saved brief after recording its hash and verify the decision fails. Explain why the reviewer has to approve the version they saw.
4. **Evaluation.** Add conflicting, missing, and misleading documents with hand-labeled outcomes. Compare a baseline and a candidate over the same held-out set. Track unsupported findings separately from status accuracy.

## Scope and production design

This project uses synthetic JSON and one fictional checklist item. The CLI stores artifacts locally; the Compose workflow adds Postgres-backed case versions, a durable job queue, leased worker claims, and persisted reviewer decisions. The API accepts a caller-supplied reviewer label and is intentionally limited to localhost development. A shared deployment still requires authenticated reviewer identities, case-level authorization, and production operational controls.

For a portfolio walkthrough, show the disputed case, explain the model/tool boundary, demonstrate a stale approval being rejected, and run the evaluator. Use GitHub's repository description: **Go agent workflow for evidence retrieval, human review, and Python evaluation using synthetic grant applications.**

## Add it to GitHub

Extract the project and open that directory. Create an empty repository on GitHub, then run these commands with its actual URL. You can also initialize it in GitHub Desktop and use **Publish repository**.

```sh
git init -b main
git add .
git commit -m "Build grant review agent and evaluation demo"
git remote add origin https://github.com/YOUR_USERNAME/grant-review-agent.git
git push -u origin main
```
