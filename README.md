# cs312-todo

A small To-Do app for [CS312](https://github.com/adulbrich/cs312) activities: something more realistic than stock nginx to point probes, load tests, proxies and log pipelines at. It is one static Go binary with SQLite and the page built in, configured only through environment variables.

```bash
docker run --rm -p 8080:8080 ghcr.io/adulbrich/cs312-todo:v1
```

Open <http://localhost:8080>. Add `-e SEED=demo` to start with five sample tasks.

## What it does

- **Tasks:** create, list, complete and delete, from the page (plain HTML forms, no JavaScript) or the JSON API.
- **Probes:** `/healthz` for liveness, `/readyz` for readiness (runs a database query).
- **Metrics:** `/metrics` in Prometheus format.
- **Logs:** one JSON line per request on stdout.
- **Version:** in the page header (color and badge), the footer, and the `X-App-Version` header.
- **Faults:** opt-in latency, error rate and database outage, set at start or changed live.
- **Seed and reset:** `SEED=demo` and `POST /reset` return to a known starting state.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `PORT` | `8080` | Listen port. |
| `DB_PATH` | `/data/todo.db` in the image, `todo.db` for the bare binary | SQLite file. `:memory:` keeps data in the process only, gone on restart. |
| `SEED` | unset | `demo` loads five sample tasks when the database is empty. |
| `ALLOW_RESET` | `false` | Enables `POST /reset`. |
| `ALLOW_FAULTS` | `false` | Enables `GET`/`POST /faults`. |
| `FAULT_LATENCY` | `0s` | Delay added to app requests, e.g. `400ms` (at most `60s`). |
| `FAULT_LATENCY_RATE` | `1` | Fraction of app requests that get the delay, `0` to `1`. |
| `FAULT_ERROR_RATE` | `0` | Fraction of app requests answered with `500`, `0` to `1`. |
| `FAULT_DB_DOWN` | `false` | Every database call fails: app routes and `/readyz` return `503`. |
| `TITLE` | `cs312-todo` | Page heading, e.g. `abc123's tasks` for checks that grep for an ONID. Surrounding whitespace is trimmed. |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |

Invalid values stop the app at startup with a message naming each bad variable.

## Endpoints

| Method and path | Purpose |
| --- | --- |
| `GET /` | The page. |
| `POST /tasks`, `POST /tasks/{id}/done`, `POST /tasks/{id}/delete` | Form actions; each redirects back to `/`. `/done` takes `done=false` to reopen; without it the task is marked done. |
| `GET /api/tasks` | List tasks (newest 200, oldest first). |
| `POST /api/tasks` | Create: `{"title": "..."}` (1 to 200 characters). Returns `201`. |
| `GET /api/tasks/{id}` | One task. |
| `PATCH /api/tasks/{id}` | Complete or reopen: `{"done": true}`. |
| `DELETE /api/tasks/{id}` | Delete. Returns `204`. |
| `GET /healthz` | Liveness: `200` while the process serves HTTP. Never touches the database. |
| `GET /readyz` | Readiness: `200` if a database query succeeds, else `503`. |
| `GET /metrics` | Prometheus metrics. |
| `POST /reset` | Only with `ALLOW_RESET=true`. Deletes every task, restarts IDs at 1, re-seeds if `SEED` is set, and returns the resulting list. |
| `GET /faults`, `POST /faults` | Only with `ALLOW_FAULTS=true`. Read or change the faults on this one instance. |

Every response carries `X-App-Version`, `X-Hostname` (the container ID in Docker, the pod name in Kubernetes) and `X-Request-ID`.

```bash
curl -s localhost:8080/api/tasks
curl -s -X POST localhost:8080/api/tasks -H 'Content-Type: application/json' -d '{"title":"Rotate the TLS certificate"}'
curl -s -X PATCH localhost:8080/api/tasks/1 -H 'Content-Type: application/json' -d '{"done":true}'
curl -s -X DELETE localhost:8080/api/tasks/1
```

## Data: persistent or throwaway

`DB_PATH` switches between the two:

- **Persistent (default).** The image writes `/data/todo.db`. Tasks survive `docker restart` but not `docker rm`. Mount a volume at `/data` to keep them past that, exactly as you would for MariaDB at `/var/lib/mysql`:

  ```bash
  docker run -d -p 8080:8080 -v todo-data:/data ghcr.io/adulbrich/cs312-todo:v1
  ```

- **Throwaway.** `DB_PATH=:memory:` keeps everything in the process. Pair it with `SEED=demo` for stateless replicas that all start from the same tasks.

The app runs as UID 65532. A named volume or a Kubernetes PVC (with `fsGroup`, as in the example) is writable out of the box. A bind mount of a host directory on Linux needs that directory to be writable by UID 65532; if it is not, the app exits with an error that names the directory and the UID.

## Seed and reset

`SEED=demo` loads the same five tasks, with the same IDs and timestamps, whenever the database is empty. With `ALLOW_RESET=true`, `POST /reset` wipes the database and loads them again, so an activity can return to a known-good state without redeploying. Output after a reset is byte-for-byte identical to a fresh start.

```bash
curl -s -X POST localhost:8080/reset
```

## Faults

Fault variables set the starting state. With `ALLOW_FAULTS=true`, `POST /faults` changes it live on the instance that receives the request; send only the fields to change.

```bash
curl -s localhost:8080/faults
curl -s -X POST localhost:8080/faults -d '{"latency": "400ms", "latency_rate": 0.05}'
curl -s -X POST localhost:8080/faults -d '{"error_rate": 0.02}'
curl -s -X POST localhost:8080/faults -d '{"db_down": true}'
curl -s -X POST localhost:8080/faults -d '{"latency": "0s", "error_rate": 0, "db_down": false}'
```

- **Scope.** Latency and errors apply to app routes (`/`, `/tasks/...`, `/api/...`). Probes, `/metrics` and the admin routes are never delayed or failed, so an error fault cannot get a pod restarted.
- **Database outage.** `db_down` fails every database call: app routes and `/readyz` return `503`, while `/healthz` stays `200`. In Kubernetes the pod drops out of the Service's endpoints and is not restarted.
- **One instance at a time.** In Kubernetes, `kubectl port-forward pod/<name> 8080:8080` reaches one pod; set the env vars on the Deployment to fault every pod.
- **Symptoms only.** At the default log level, nothing in logs or metrics names an active fault. It shows up as slower requests, `5xx` responses and failing readiness, the way a real incident does.

## Observability

**Metrics** (`/metrics`):

- `http_request_duration_seconds{method,path,status}`: a histogram per route pattern (`path="/api/tasks/{id}"`, not one series per ID; `path="unmatched"` for requests that match no route, `404` or `405`). Buckets include `0.3` for 300 ms latency objectives.
- `todo_tasks{state="open|done"}`: counted from the database at scrape time; absent while the database is unavailable.
- `todo_build_info{version,goversion}`.
- `go_sql_*{db_name="todo"}`: connection pool stats, including how long requests waited for a connection.
- The standard `go_*` and `process_*` metrics.

**Logs** are JSON on stdout, one line per request:

```json
{"timestamp":"2026-01-05T09:00:00.000Z","level":"info","message":"request","service":"cs312-todo","request_id":"c3866ccfe00029609bdcff672b1433da","method":"GET","path":"/","http_status":200,"duration_ms":1.082,"bytes":5614,"remote_ip":"10.244.0.7","forwarded_for":"192.168.49.1","user_agent":"curl/8.7.1"}
```

- Requests to `/healthz`, `/readyz` and `/metrics` log at `debug` when they succeed and at `warn` when they fail.
- `5xx` responses log at `error`, and a failed database call on an app route or `POST /reset` adds a `database error` line with the cause. A request whose client gave up logs as `499`, not as a database error.
- An incoming `X-Request-ID` (for example nginx's `$request_id`) is kept, so proxy and app log lines can be matched; otherwise the app generates one.

## Shutdown

On `SIGTERM` or `Ctrl-C` the app stops taking new connections and lets open requests finish for up to 8 seconds, then exits `0`, inside the 10 seconds `docker stop` waits. A second `Ctrl-C` exits at once.

## Versions

Images are published to `ghcr.io/adulbrich/cs312-todo` for `linux/amd64` and `linux/arm64`. A release tag `v1.2.3` publishes `v1.2.3`, `v1.2` and `v1`. There is no `latest`: pin a version.

The major version sets the page color: `v1` is blue, `v2` is green. Both are built from the same code, so a rollout from `v1` to `v2` changes only what you can see:

```bash
while true; do curl -s -o /dev/null -D - localhost:8080/ | grep -i -E 'x-app-version|x-hostname'; sleep 0.5; done
```

Builds of `main` are tagged `main` and `sha-<commit>` and show a gray `main-<commit>` badge.

## Examples

The examples turn on `ALLOW_RESET`, and the Kubernetes one also `ALLOW_FAULTS`, so anyone who can reach the app can wipe its tasks or slow it down. That suits a laptop or a class cluster. On a machine with a public address, remove those variables or keep the port private.

### Docker Compose: nginx in front

[`examples/compose`](examples/compose) runs the app behind nginx in a separate container. nginx waits for the app's healthcheck, passes `X-Forwarded-For` and `X-Request-ID`, and logs the request ID and upstream timing for every request except its own healthcheck.

```bash
cd examples/compose
docker compose up -d --wait
curl -i localhost:8080/
docker compose logs proxy app
docker compose down -v
```

`--wait` returns once both containers pass their healthchecks, so the first request does not race nginx starting. The healthchecks run every 2 seconds, so `--wait` returns within a few seconds.

The app image has no shell or curl, so its healthcheck runs `/todo healthcheck`, which exits `0` when `/healthz` answers `200`. nginx's healthcheck fetches `/healthz` through the proxy from inside its container, and nginx leaves those requests out of its access log.

### Kubernetes: minikube and k3s

[`examples/k8s`](examples/k8s) has a PersistentVolumeClaim, a Deployment with two replicas sharing it, a Service, and an Ingress with no class set, so it uses the cluster's default controller.

```bash
kubectl apply -f examples/k8s/
kubectl rollout status deployment/cs312-todo
```

- **minikube:** `minikube addons enable ingress` (or the `traefik` addon), then `minikube tunnel` and open <http://localhost>. Without an ingress: `kubectl port-forward service/cs312-todo 8080:80`.
- **k3s:** Traefik is installed and is the default class, so the app answers on port 80 of the node.
- **Graceful rollouts.** A `preStop` sleep (Kubernetes 1.30 or later) keeps a terminating pod serving for 5 seconds while the Service and ingress stop routing to it. Under steady traffic, a rollout without it dropped a couple of requests; with it, none.
- **Single node only, as written.** The two replicas share one SQLite file, which works because a ReadWriteOnce volume can be mounted by every pod on the same node. On a multi-node cluster, use `replicas: 1`. The comment at the top of [`deployment.yaml`](examples/k8s/deployment.yaml) also shows the stateless variant.

Roll out v2 and watch the color change. In a second terminal, watch through the ingress, not `kubectl port-forward`, which attaches to one pod and disconnects when the rollout replaces it. Set `HOST` to `localhost` on minikube with the tunnel running, or to the node's IP on k3s:

```bash
HOST=localhost
while true; do curl -s -o /dev/null -D - "$HOST/" | grep -i -E 'x-app-version|x-hostname'; sleep 0.5; done
```

With no ingress, watch from inside the cluster instead:

```bash
kubectl run watch --rm -it --restart=Never --image=curlimages/curl -- sh -c 'while true; do curl -s -o /dev/null -D - http://cs312-todo/ | grep -i x-app-version; sleep 0.5; done'
```

Then, in the first terminal:

```bash
kubectl set image deployment/cs312-todo app=ghcr.io/adulbrich/cs312-todo:v2
kubectl rollout status deployment/cs312-todo
```

For a few seconds both versions answer, then only v2.

Take one pod's database down and watch it leave the endpoints without restarting:

```bash
POD=$(kubectl get pods -l app.kubernetes.io/name=cs312-todo -o name | head -1)
kubectl port-forward "$POD" 8081:8080 &
PF=$!
until curl -s -o /dev/null localhost:8081/healthz; do sleep 0.2; done
curl -s -X POST localhost:8081/faults -d '{"db_down": true}'
```

Within about 10 seconds, that pod's READY drops to `0/1` while RESTARTS stays `0`, and its endpoint turns not ready, so the Service and the ingress stop sending it traffic:

```bash
kubectl get pods -l app.kubernetes.io/name=cs312-todo -w   # Ctrl-C to stop watching
kubectl get endpointslices -l kubernetes.io/service-name=cs312-todo -o custom-columns='POD:.endpoints[*].targetRef.name,READY:.endpoints[*].conditions.ready'
```

Bring it back and stop the port-forward:

```bash
curl -s -X POST localhost:8081/faults -d '{"db_down": false}'
kill "$PF"
```

## Development

```bash
go test -race ./...
go run .                                  # http://localhost:8080, data in ./todo.db
DB_PATH=:memory: SEED=demo go run .
docker build --build-arg VERSION=v1.0.0 -t cs312-todo .
```

CI runs `go vet` and the tests on every pull request and builds the image for both architectures. Pushes to `main` and `v*.*.*` tags publish it. Dependabot proposes Go module, GitHub Actions and base image updates weekly.

To release, tag a commit and push the tag:

```bash
git tag v1.0.1 && git push origin v1.0.1
```

The v1 and v2 lines share one codebase. Tag the same commit `v1.x.y` and `v2.x.y` to ship a fix to both.

## License

[MIT](LICENSE)
