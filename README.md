# Password Strength Analyzer — SIS Checkpoint 3

This Go application analyzes sample passwords asynchronously through an HTTP API. It uses the Checkpoint 1 analyzer and in-memory task store and the Checkpoint 2 worker pool and bounded queue. Use invented sample passwords. The service retains submitted strings in memory, and the five-rule score is for the course exercise.

## Build and run

Use Go 1.27.1 or newer. The application has no third-party dependencies.

```bash
go build -o sis .
./sis
```

You can also run `go run .` from the repository root. The server listens on `127.0.0.1:8080` by default. Pass `-addr` to use a different address, for example `./sis -addr 127.0.0.1:8081`.

## HTTP API

### Submit a task with `POST /tasks`

Send a JSON object with a nonblank `password` string.

```bash
curl -i -X POST http://127.0.0.1:8080/tasks \
  -H 'Content-Type: application/json' \
  -d '{"password":"Example123!"}'
```

The server returns `202 Accepted` and a `Location: /tasks/1` header with the task URL. The ID depends on how many tasks have been accepted since the process started.

```json
{"id":1,"status":"queued"}
```

### Read a task with `GET /tasks/{id}`

```bash
curl -i http://127.0.0.1:8080/tasks/1
```

An existing task returns `200 OK`. While the task is `queued` or `processing`, the response contains its ID and status. A `completed` task includes the analysis result.

```json
{
  "id": 1,
  "status": "completed",
  "result": {
    "score": 5,
    "strength": "Strong",
    "length": 11,
    "has_upper": true,
    "has_lower": true,
    "has_digit": true,
    "has_special": true
  }
}
```

A `failed` task includes an `error` field. Task responses omit the original password. The analyzer awards one point each for a length of at least eight Unicode characters, an uppercase letter, a lowercase letter, a digit, and a punctuation or symbol character. Scores of 0–2 are Weak, 3–4 are Medium, and 5 is Strong.

| HTTP status | When it is returned |
| --- | --- |
| `400 Bad Request` | Invalid input, malformed JSON, or an invalid task ID |
| `404 Not Found` | No task has the requested ID |
| `408 Request Timeout` | The submission context ended before acceptance and the server can still reply |
| `413 Request Entity Too Large` | The request body exceeds 64 KiB |
| `503 Service Unavailable` | The queue is full or the worker pool is unavailable |

Errors from these endpoints include a JSON message such as `{"error":"task queue is full"}`.

## Worker pool and task lifecycle

The server starts two reusable workers with a queue capacity of ten waiting tasks. The POST handler validates the input and asks the service to assign an ID, store the task, and enqueue it as one operation. A full queue causes immediate rejection without storing a task. The handler returns the queued snapshot as soon as the service accepts it.

Workers take IDs from the queue, set their tasks to `processing`, and run analysis outside the service lock. They then store the result or error and set each task to `completed` or `failed`. The service synchronizes task and queue updates. GET reads a snapshot, so each response reflects one consistent state even when workers and other requests are active.

The earlier service methods remain available to Go callers. `CreateTask` stores a `pending` task, `SubmitTask` enqueues it, and a full queue leaves that separately created task pending. `ProcessTask` supports synchronous processing before the pool starts.

## Cancellation and shutdown

The POST handler passes its request context to the submission operation. Once accepted, the task runs under a worker-owned context and can finish after the client disconnects. Each worker gives an analysis five seconds from the start of processing. A canceled or timed-out analysis becomes `failed` with an error and no result.

Press Ctrl+C or send SIGTERM to shut down. The service first stops accepting new tasks and closes the queue. The HTTP server finishes in-flight requests while workers drain accepted tasks. The application waits for the HTTP server and workers within a shared ten-second deadline. If the deadline expires, it reports the timeout, closes any remaining HTTP connections, and cancels worker processing.

## Verify

Run these commands from the repository root. `gofmt -l .` should print no filenames.

```bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
```

The tests cover the analyzer, task lifecycle, asynchronous HTTP requests, concurrent access, full queues, cancellation, timeouts, and graceful shutdown.
