# FlowBridge

FlowBridge runs async workflow aggregation tasks and exposes bridge-owned task status.

## Run

Edit `config.json` first:

```json
{
  "addr": ":8080",
  "backend_base_url": "http://your-backend:8000",
  "db_path": "flowbridge.db",
  "worker_concurrency": 8,
  "callback_concurrency": 8,
  "worker_queue_size": 10000,
  "max_runnable_tasks": 10000,
  "max_submit_retries": 8,
  "max_poll_errors": 10,
  "max_task_not_found": 60,
  "poll_interval": "3s",
  "request_timeout": "15s",
  "task_timeout": "72h",
  "http_timeout": "30s"
}
```

Then start:

```bash
go run .
```

## Docker Compose

```bash
docker compose up -d --build
```

The service listens on:

```text
http://127.0.0.1:8080
```

SQLite data is persisted under:

```text
Docker volume: flowbridge-data
```

Do not use `docker compose down -v` unless you intentionally want to delete the DB volume.

## Kubernetes

The [Kubernetes deployment guide](deploy/k8s/README.md) includes manifests for a single-replica deployment with persistent SQLite storage and commands to build, deploy, and verify the service.

## Smoke Tests

Lightweight service health test:

```bash
FLOWBRIDGE_BASE_URL=https://your-flowbridge-domain \
COUNT=30 \
CONCURRENCY=5 \
bash scripts/smoke_health.sh
```

Small real workflow test:

```bash
FLOWBRIDGE_BASE_URL=https://your-flowbridge-domain \
FLOWBRIDGE_APIKEY=your-user-api-key \
COUNT=5 \
CONCURRENCY=2 \
bash scripts/workflow_smoke.sh
```

Keep `COUNT` and `CONCURRENCY` small for production smoke tests. The workflow test submits real backend jobs.
Both scripts also accept `CURL_CONNECT_TIMEOUT` and `CURL_MAX_TIME`; every probe is bounded so a broken connection cannot hang the smoke run.

`task_timeout` is a hard end-to-end deadline measured from task creation and is preserved across retries and service restarts. The default is `72h`; non-positive values fall back to that value, so a stalled upstream task cannot occupy a worker forever. On the first upgrade from a database without deadline metadata, existing runnable tasks are given one fresh timeout window rather than failed retroactively.

`request_timeout` applies a deadline to API and admin request contexts, including time waiting for SQLite, so cooperative request work does not remain stuck indefinitely.

`max_runnable_tasks` caps the combined pending/running backlog (default `10000`). New submissions receive HTTP 503 plus `Retry-After` when that limit is reached, protecting SQLite from unbounded overload. Override it with `FLOWBRIDGE_MAX_RUNNABLE_TASKS` after sizing the deployment.

`max_submit_retries` controls retries for temporary backend submit failures such as HTTP 429 and 5xx responses. Ambiguous outcomes (5xx, network interruption, or an unreadable success response) are checked by the stable backend step `task_id` before any retry; explicit non-retryable 4xx responses still fail fast.

The workflow smoke script defaults to this request shape:

```bash
curl --location 'http://43.213.13.89:7070/api/public/generate/undress/anime/video' \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/x-www-form-urlencoded' \
  --header 'Apikey: your-user-api-key' \
  --data-urlencode 'source_path=http://allenflux.tech:8000/files/44e8e840819be8e0638087a2.jpg' \
  --data-urlencode 'title=auto generated curl' \
  --data-urlencode 'fee=10' \
  --data-urlencode 'incoming_prompt=' \
  --data-urlencode 'scene_name=goal_kick_portugal' \
  --data-urlencode 'output_format=video'
```

Use another config file:

```bash
FLOWBRIDGE_CONFIG=/path/to/config.json go run .
```

Environment variables still override the config file when set.

## APIs

Submit anime image-to-video workflow:

```text
POST /api/public/generate/undress/anime/video
```

Pass the user's backend API key on each request:

```bash
curl --location 'http://127.0.0.1:8080/api/public/generate/undress/anime/video' \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/x-www-form-urlencoded' \
  --header 'Apikey: your-user-api-key' \
  --data-urlencode 'source_path=http://allenflux.tech:8000/files/44e8e840819be8e0638087a2.jpg' \
  --data-urlencode 'title=auto generated curl' \
  --data-urlencode 'fee=10' \
  --data-urlencode 'incoming_prompt=' \
  --data-urlencode 'scene_name=venom_transform' \
  --data-urlencode 'video_scene_name=disney_real_anime_greet' \
  --data-urlencode 'output_format=video'
```

### Authentication and header forwarding

For v2 authentication, add `X-SECRET-KEY: your-secret-key` (or the compatible
`SECRETKEY` header) alongside `Apikey` / `X-API-KEY`. API Key remains required.
The backend chooses v1 when Secret Key is absent or blank, and handles v2
validation and fallback itself. FlowBridge forwards both Secret Key aliases;
the backend gives `X-SECRET-KEY` priority over `SECRETKEY`.

FlowBridge copies the incoming HTTP request headers without a name filter.
It preserves empty and repeated values, including headers named by `Connection`.
The same headers accompany both submissions, polling, retries and submission
verification. A JSON `backend_headers` field cannot override HTTP headers.

The video step also carries HTTP headers returned when the backend accepted
the image task and when the image task reached `status: 2`. For each name, the
caller’s complete value list takes priority, followed by the successful result
and then the acceptance response. For example, an `X-Trace` supplied by the
caller stays unchanged, and a new `X-Job-Token` from the image result goes to
the video endpoint and its task queries. The image response's `Content-Type`,
`Content-Length` and `Content-Encoding` describe only that response body.

FlowBridge fills in missing `Accept`, `User-Agent` and API key headers. The
body or form key, then `Apikey`, then `X-API-KEY` determine the key used for
validation, missing aliases and the task query parameter. Each step encodes
its fields as JSON, multipart or URL-encoded form data to match the caller's
`Content-Type`. URL-encoded form data is the default.

Go's HTTP client handles header casing, the configured backend host and
message framing, including the actual body length. Requests with
connection-specific headers use HTTP/1.1. Backend redirects must stay on the
same scheme, host and port.

FlowBridge stores the original headers and first-step response headers in
SQLite for recovery after a restart. Protect this database like the API key.
FlowBridge keeps these headers out of public task responses, admin displays
and completion callbacks.

### Workflow completion callback

Set `notify_url` when submitting a workflow to have FlowBridge send a JSON
`POST` when the overall task succeeds or fails. FlowBridge keeps the callback
URL for its own use. The body is a P0-format task object. Both `task_id` and
`uuid` contain the FlowBridge `task_id` returned at submission. FlowBridge
recalculates `sign` for this object using the P0 algorithm.

- `status: 2` means success. `error_code` is `SUCCESS` and `out_data` preserves
  the final P0 result format, including encrypted output details when present.
- `status: -1` means failure. `error` describes the failure and `error_code`
  preserves P0's failure code when available, with `FAILED` as the fallback.

Dedicated callback workers deliver notifications independently of workflow
workers. Concurrency defaults to eight and can be set with `callback_concurrency`
or `FLOWBRIDGE_CALLBACK_WORKERS`. Each HTTP attempt has a 10-second timeout and
any 2xx response acknowledges delivery. Temporary network errors and HTTP 408,
429, and 5xx responses are retried with exponential backoff and jitter, up to
six total attempts. Pending deliveries resume from SQLite after a restart.

If a response is lost after the receiver processes the callback, a retry can
deliver it again. Use `task_id` to deduplicate deliveries. During rollout, P0 may
still send callbacks for steps it received with a `notify_url` before the upgrade.

### Minimax H3 character-turnaround workflow

This dedicated FlowBridge route accepts one scene only:

```text
POST /api/public/generate/videos/scenes/minimax-h3/multi
scene_name=character_turnaround_sheet_h3
```

It waits for the intermediate image before submitting the video step:

| Step | Backend endpoint | `scene_name` |
| --- | --- | --- |
| Image | `/api/public/generate/undress/anime` | `character_turnaround_sheet_h3` |
| Video | `/api/public/generate/videos/scenes/minimax-h3/multi` | `character_turnaround_sheet_h3` |

`Apikey` is required and is forwarded to both steps. If supplied, `video_scene_name` must equal `scene_name`. The intermediate image is explicitly created without encryption or watermarking. The final video request receives the intermediate image URL and the request's `bid`, `app_id`, `fee`, and `video_format` metadata. Values such as `video_format=image/webp` are forwarded only to this final video step. If the caller supplies `is_encrypt=true`, it is likewise forwarded only to the final step. Omitting it preserves the backend's existing default.

```bash
curl --location 'http://127.0.0.1:8080/api/public/generate/videos/scenes/minimax-h3/multi' \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/x-www-form-urlencoded' \
  --header 'Apikey: your-user-api-key' \
  --data-urlencode 'source_path=https://example.com/source.jpg' \
  --data-urlencode 'scene_name=character_turnaround_sheet_h3' \
  --data-urlencode 'incoming_prompt=' \
  --data-urlencode 'fee=10' \
  --data-urlencode 'video_format=image/webp' \
  --data-urlencode 'is_encrypt=true'
```

### Dedicated one-to-one 10Eros image-to-video API

The four 10Eros pipelines use a separate FlowBridge endpoint:

```text
POST /api/public/generate/10eros/image-to-video
```

See the [Chinese API guide](docs/10eros-image-to-video-api.md) and the [YApi-importable Swagger file](docs/flowbridge-10eros-openapi.json) for the complete contract.

Do not submit these four scenes to the legacy `/api/public/generate/undress/anime/video` route. That route remains dedicated to the original anime-undress workflow and rejects 10Eros scenes with a pointer to the new endpoint.

The dedicated endpoint orchestrates these scene-specific pipelines:

| `scene_name` | Image step | Video step |
| --- | --- | --- |
| `gay_doggy_10eros` | `/api/public/generate/qwen/two-image` | `/api/public/generate/videos/scenes/8s/ltx` |
| `gay_cumshot_10eros` | `/api/public/generate/undress/anime` | `/api/public/generate/videos/scenes/8s/ltx` |
| `gay_anal_creampie_10eros` | `/api/public/generate/undress/anime` | `/api/public/generate/videos/scenes/8s/ltx` |
| `lesbian_kiss_10eros` | `/api/public/generate/qwen/two-image` | `/api/public/generate/videos/scenes/8s/ltx` |

For these four scenes, the image and video scene names are locked one-to-one. Omit `video_scene_name`, or pass the same value as `scene_name`. Both `gay_doggy_10eros` and `lesbian_kiss_10eros` require `target_path` for the second input image.

```mermaid
flowchart LR
    A["source_path + target_path<br/>Doggy / Lesbian"] --> B["Qwen two-image<br/>is_encrypt=false<br/>is_watermark=false"]
    C["source_path<br/>Cumshot / Anal"] --> D["Undress Anime image<br/>is_encrypt=false<br/>is_watermark=false"]
    B --> E["LTX 8s video<br/>final encryption and watermark settings"]
    D --> E
```

The extended parameters are:

- `qwen_incoming_prompt`: image-step prompt; falls back to `incoming_prompt`.
- `wan_incoming_prompt`: LTX video-step prompt; falls back to `incoming_prompt`.
- `audio_enabled`: LTX audio switch, default `true`; explicit `false` is preserved.
- `video_format`: `video/h264-mp4` (default) or `video/h265-mp4`.
- `is_encrypt`: controls the final video. The intermediate image is always explicitly unencrypted so its URL can be consumed by LTX. This also applies to the Qwen two-image route's new encryption parameter.
- `is_watermark` (alias `watermark`): controls only the final video and defaults to `true`. Every intermediate image is explicitly generated with `is_watermark=false`, so a watermark is never applied twice.
- `bid`, `app_id`, `fee`, `title`, and `hash_key` are forwarded where the selected backend endpoint supports them.
- `notify_url` sets the destination for the [workflow completion callback](#workflow-completion-callback).

Two-image example:

```bash
curl --location 'http://127.0.0.1:8080/api/public/generate/10eros/image-to-video' \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/x-www-form-urlencoded' \
  --header 'Apikey: your-user-api-key' \
  --data-urlencode 'source_path=https://example.com/person-1.jpg' \
  --data-urlencode 'target_path=https://example.com/person-2.jpg' \
  --data-urlencode 'scene_name=lesbian_kiss_10eros' \
  --data-urlencode 'qwen_incoming_prompt=' \
  --data-urlencode 'wan_incoming_prompt=' \
  --data-urlencode 'audio_enabled=true' \
  --data-urlencode 'is_watermark=true' \
  --data-urlencode 'is_encrypt=false' \
  --data-urlencode 'video_format=video/h264-mp4'
```

### Dedicated second-batch 10Eros image-to-video API

The second batch has its own FlowBridge endpoint:

```text
POST /api/public/generate/10eros/batch-2/image-to-video
```

See the [Chinese API guide](docs/10eros-batch2-image-to-video-api.md) and the [YApi-importable Swagger file](docs/flowbridge-10eros-batch2-openapi.json) for the complete contract.

All 10 scenes run the same two-step workflow: FlowBridge submits the image step to `/api/public/generate/qwen/two-image`, waits for the intermediate image URL, and passes it as `source_path` to `/api/public/generate/videos/scenes/8s/ltx`. The same `scene_name` is used for both steps.

| `scene_name` | Input rule |
| --- | --- |
| `gay_oral_cumshot_10eros` | `source_path` only; omit `target_path` |
| `lesbian_cunnilingus_10eros` | `source_path` only; omit `target_path` |
| `gay_bondage_10eros` | `source_path` only; omit `target_path` |
| `gay_crossdressing_10eros` | `source_path` only; omit `target_path` |
| `gay_butt_slap_10eros` | `source_path` only; omit `target_path` |
| `gay_kneeling_doggy_10eros` | `source_path` only; omit `target_path` |
| `lesbian_strap_on_10eros` | `source_path` + required `target_path` |
| `lesbian_doggy_10eros` | `source_path` + required `target_path` |
| `lesbian_cowgirl_10eros` | `source_path` + required `target_path` |
| `gay_bar_doggy_10eros` | `source_path` + required `target_path` |

`video_scene_name` may be omitted; if supplied, it must equal `scene_name`.

The intermediate Qwen image is always submitted with `is_encrypt=false` and `is_watermark=false`. The requested `video_format` and `is_encrypt` values are sent only to the final LTX video step; `video_format` defaults to `video/h264-mp4`, and `is_encrypt` defaults to `false`.

Query bridge task:

```text
GET /api/public/task?task_id=bridge_xxx
POST /api/public/task
POST /api/public/task/details
```

Batch query uses the same root JSON-array contract as the backend public API, with at most 1,000 task IDs per request. Results follow the first occurrence of each requested task ID; unknown IDs are omitted unless none of the requested tasks exist. Combined stored result payloads are capped at 32 MiB per response to prevent memory amplification; oversized batches return HTTP 413 and should be split.

```bash
curl --location 'http://127.0.0.1:8080/api/public/task/details' \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/json' \
  --header 'Apikey: your-user-api-key' \
  --data '["bridge_task_a", "bridge_task_b"]'
```

Query the P0 task IDs and UUIDs for both steps of a FlowBridge workflow.

```text
GET /api/public/task/backend-ids?task_id=bridge_xxx
```

Use the FlowBridge `task_id` from the create response. The API returns HTTP 200 with the P0 `task_id` and `uuid` available for each step. Each field is `null` until its value is available. A missing or blank query ID returns HTTP 400. An unknown FlowBridge ID returns HTTP 404.

```json
{
  "task_id": "bridge_xxx",
  "workflow_type": "10eros_batch2_image_to_video",
  "steps": [
    {"step_name": "anime_image", "task_id": "p0-image", "uuid": "p0-image-uuid"},
    {"step_name": "anime_video", "task_id": null, "uuid": null}
  ]
}
```

Admin console:

```text
/admin/workflows
/admin/workflows/{task_id}
```

The tab favicon is a locally embedded `FB` letter-mark SVG (`static/favicon.svg`), so it does not depend on a CDN at request time.

Liveness and readiness probes:

```text
GET /healthz
GET /readyz
```

`/readyz` verifies SQLite access and reports whether submissions are being accepted, the configured runnable-task ceiling, runnable task count, worker count, and in-memory queue depth/capacity. Docker Compose uses this endpoint for its bounded health check.

## Reliability Notes

- Submitted tasks are persisted to SQLite before worker execution.
- Each backend step gets a stable derived `task_id`; a recovered running step checks for an already accepted backend task before submitting again.
- Worker queue overflow does not block requests; pending tasks are recovered from DB, while the durable runnable backlog is capped by `max_runnable_tasks`.
- Worker and HTTP handlers recover from panics and return/record failures.
- Backend `status=2` means success, `status=-1` means failed, and `status=3` keeps polling. Missing or unknown statuses fail after `max_poll_errors` instead of polling forever.
- Worker retries share the persisted task-creation deadline. Existing runnable tasks are grandfathered once when the deadline column is introduced.
- Shutdown cancels workers while HTTP requests drain, waits within one bounded budget, and Docker Compose grants a 35-second stop window before forcing termination.
- Tune `FLOWBRIDGE_WORKERS` carefully because each worker can hold one backend workflow while polling.
