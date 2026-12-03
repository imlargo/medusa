# Dashboards and alerts

An API built on Medusa exports Prometheus metrics for its requests, and its worker for its jobs. This page says how to scrape them, how to load the dashboards and alert rules in [`ops/`](../ops), and what each alert means.

| File | What it is |
|---|---|
| `ops/grafana/medusa-http.json` | Dashboard: request rate, errors and latency, overall and by route |
| `ops/grafana/medusa-jobs.json` | Dashboard: queue depth and age, failed jobs, runs and run time by kind |
| `ops/prometheus/alerts.yaml` | Five alert rules for Prometheus or any ruler that reads its format |
| `ops/prometheus/alerts_test.yaml` | Their tests, for `promtool test rules` |

## What is measured

| Metric | Labels | From |
|---|---|---|
| `http_requests_total` | `method`, `path`, `status` | The API, `middleware.Metrics` |
| `http_request_duration_seconds` | `method`, `path`, `status` | The API |
| `jobs_runs_total` | `queue`, `kind`, `outcome` (`succeeded`, `failed`) | The worker, per run |
| `jobs_run_duration_seconds`, `jobs_wait_seconds` | `queue`, `kind` | The worker, per run |
| `jobs_ready`, `jobs_scheduled`, `jobs_running`, `jobs_failed`, `jobs_oldest_ready_seconds` | `queue` | The worker, read from the table at each scrape |

`path` is the route template (`/v1/things/{id}`), never the URL, and a request no route matched is counted under one label. Event streams and websockets are not measured: they last as long as the client stays.

The five `jobs_*` gauges describe the queue, not the process that reports them. Every worker reports the same numbers, so the dashboards and the rules take the maximum across workers. A sum would multiply the depth by the number of workers.

## Scrape the API and the worker

The API serves `/metrics` on its port and the worker on `WORKER_PORT` (8001). Neither asks for a credential: keep both off the public network, the API's at the ingress.

```yaml
scrape_configs:
  - job_name: api
    static_configs:
      - targets: ["api:8000"]
  - job_name: worker
    static_configs:
      - targets: ["worker:8001"]

rule_files:
  - /etc/prometheus/medusa/alerts.yaml
```

The HTTP dashboard has a `Job` variable filled from the `job` label, so the name `api` is not fixed. The alert rules aggregate over everything the Prometheus scrapes: if it scrapes several applications, add a matcher (`{job="api"}`) to each expression of your copy.

## Load the dashboards

In Grafana, **Dashboards**, **New**, **Import**, upload the JSON file and pick the Prometheus data source. The data source is a variable of the dashboard, so the file holds no data source ID.

To provision them from files instead, mount `ops/grafana` and point a provider at it:

```yaml
apiVersion: 1
providers:
  - name: medusa
    type: file
    options:
      path: /var/lib/grafana/dashboards/medusa
```

The dashboards have fixed UIDs (`medusa-http`, `medusa-jobs`), so importing a newer version replaces the old one. Changes made in Grafana are lost then: copy a dashboard under another UID before changing it.

## The alerts

| Alert | Fires when | Severity | First look |
|---|---|---|---|
| `MedusaHTTPErrorRateHigh` | Over 5% of requests are 5xx for 5 minutes, with at least one request every 10 seconds | page | "Server errors by route", then the log lines of those requests, by request ID |
| `MedusaHTTPLatencyHigh` | A route's p95 is over 1 second for 10 minutes | ticket | "p95 latency by route"; a trace of the route if tracing is on |
| `MedusaQueueAgeHigh` | The oldest due job of a queue has waited over 5 minutes, for 5 minutes | page | Whether the workers of that queue run; then "p95 run time by kind" |
| `MedusaJobsGivenUp` | A queue has more failed jobs than 15 minutes ago | ticket | The queue admin (`/queue/` on the worker's port) lists them with their errors |
| `MedusaJobRunsFailing` | Over 20% of the runs of a kind return an error for 15 minutes | ticket | The worker's log, by kind |

`severity` is a label for the Alertmanager route: `page` is meant to wake someone, `ticket` to wait for working hours.

What to change for your application:

- **Latency.** One second suits an API that answers from its database. Lower it for routes with a tighter promise. Routes that are slow by design (an export, an upload) need their own rule or an exclusion: `path!="/v1/exports"`. The histogram's largest bucket is 10 seconds, so a threshold above that never fires.
- **Queue age.** Five minutes suits jobs a user waits on, such as mail. A queue of long batch work needs more: add `queue!="batch"` to the rule and a second rule for that queue.
- **Failed runs.** A kind that calls an unreliable provider retries often by design: raise its ratio, or exclude it and rely on `MedusaJobsGivenUp`.
- **Traffic floors.** The error and latency rules ignore less than one request every 10 seconds, so a quiet API does not page for one failed request. An API that is always quiet needs a lower floor.

`MedusaJobsGivenUp` fires for the 15 minutes after a job is given up and then ends, while the job stays failed until someone retries or deletes it. The "Failed" panel shows how many are waiting.

Not covered by these rules, because it depends on how you deploy: a target that is down (`up == 0`), restarts, memory, and the database itself. A worker that is down shows here only once its queue's oldest job is five minutes late.

## Check the rules after changing them

```sh
docker run --rm -v "$PWD/ops/prometheus:/rules:ro" -w /rules --entrypoint promtool prom/prometheus:v3.5.0 test rules alerts_test.yaml
```

CI runs the same command, and `promtool check rules`. A test of the core (`metrics/ops_test.go`) fails when a dashboard or a rule reads a metric the code does not export, or when a metric is read by none of them.
