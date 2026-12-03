# Dashboards and alerts

An API built on Medusa exports Prometheus metrics for its requests, and its worker for its jobs. This page says how to scrape them, how to load the dashboards and alert rules in [`ops/`](../ops), and what each alert means.

| File | What it is |
|---|---|
| `ops/grafana/medusa-http.json` | Dashboard: request rate, errors and latency, overall and by route |
| `ops/grafana/medusa-jobs.json` | Dashboard: queue depth and age, failed jobs, runs and run time by kind |
| `ops/prometheus/alerts.yaml` | Six alert rules for Prometheus or any ruler that reads its format |
| `ops/prometheus/alerts_test.yaml` | Their tests, for `promtool test rules` |

## What is measured

| Metric | Labels | From |
|---|---|---|
| `http_requests_total` | `method`, `path`, `status` | The API, `middleware.Metrics` |
| `http_request_duration_seconds` | `method`, `path`, `status` | The API |
| `account_sign_ins_total` | `result` (`accepted`, `refused`, `slowed`, `failed`), `client` (`known`, `unknown`) | The example app, per password sign-in |
| `jobs_runs_total` | `queue`, `kind`, `outcome` (`succeeded`, `failed`) | The worker, per run |
| `jobs_run_duration_seconds`, `jobs_wait_seconds` | `queue`, `kind` | The worker, per run |
| `jobs_ready`, `jobs_scheduled`, `jobs_running`, `jobs_failed`, `jobs_oldest_ready_seconds` | `queue` | The worker, read from the table at each scrape |

`path` is the route as Gin writes it (`/v1/things/:id`), never the URL, and a request no route matched has `path="unmatched"`. Event streams and websockets are not measured, since they last as long as the client stays, nor are `OPTIONS` preflights.

The health probes (`/health`, `/ready`) and the scrapes of `/metrics` are requests too, and are counted. The error-rate rule and the two share panels of the dashboard leave them out: on a quiet API they are most of the traffic, and `/ready` answers 503 while a replica drains. If your probe paths differ, change `path!~"/health|/ready|/metrics"` in the rule and in those two panels.

The five `jobs_*` gauges describe the queue, not the process that reports them. Every worker reports the same numbers, so the dashboards and the rules take the maximum across workers. A sum would multiply the depth by the number of workers.

## Scrape the API and the worker

The API serves `/metrics` on its port and the worker on `WORKER_PORT` (8001). Neither asks for a credential: keep both off the public network, the API's at the ingress. With `ADMIN_PORT` set, the API serves `/metrics` on that port and no longer on its own: scrape `api:9090` in place of `api:8000` below. Probes and scrapes that go to the admin port are not requests of the API and are not counted.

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

Both dashboards have a `Job` variable filled from the `job` label, so those names are not fixed there. One rule does name the worker's job: `MedusaWorkerDown` reads `up{job="worker"}`. Change it in your copy if the worker's scrape job has another name, or the alert fires from the start. The other rules aggregate over everything the Prometheus scrapes: if it scrapes several applications, add a matcher (`{job="api"}`) to each expression.

Only the worker reports the queue. With every worker down, Prometheus has no `jobs_*` series, and the rules that read them are silent: `MedusaWorkerDown` is the alert for that.

## Load the dashboards

In Grafana, **Dashboards**, **New**, **Import**, and upload the JSON file. Then choose the Prometheus data source in the **Data source** dropdown at the top of the dashboard: it is a variable of the dashboard, so the file holds no data source ID and the import does not ask for one.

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
| `MedusaHTTPErrorRateHigh` | Over 5% of requests are 5xx for 5 minutes, with at least one request every 10 seconds, probes and scrapes left out | page | "Server errors by route", then the log lines of those requests, by request ID |
| `MedusaHTTPLatencyHigh` | A route's p95 is over 1 second for 10 minutes | ticket | "p95 latency by route"; a trace of the route if tracing is on |
| `MedusaWorkerDown` | No target of the scrape job `worker` has answered for 5 minutes | page | Whether the worker processes run and can reach the database |
| `MedusaQueueAgeHigh` | The oldest due job of a queue has waited over 5 minutes, for 5 minutes | page | Whether the workers of that queue run; then "p95 run time by kind" |
| `MedusaJobsGivenUp` | A queue has more failed jobs than 15 minutes ago, for 2 minutes | ticket | The queue admin lists them with their errors (`/queue/` on the worker's port, served when `QUEUE_ADMIN_TOKEN` is set) |
| `MedusaJobRunsFailing` | Over 20% of the runs of a kind return an error for 15 minutes | ticket | The worker's log, by kind |

`severity` is a label for the Alertmanager route: `page` is meant to wake someone, `ticket` to wait for working hours.

What to change for your application:

- **Latency.** One second suits an API that answers from its database. Lower it for routes with a tighter promise. Routes that are slow by design (an export, an upload) need their own rule or an exclusion: `path!="/v1/exports"`. The histogram's largest bucket is 10 seconds, so a threshold above that never fires.
- **Queue age.** Five minutes suits jobs a user waits on, such as mail. A queue of long batch work needs more: add `queue!="batch"` to the rule and a second rule for that queue.
- **Failed runs.** A kind that calls an unreliable provider retries often by design: raise its ratio, or exclude it and rely on `MedusaJobsGivenUp`. The rule needs more than 5 runs of the kind in 15 minutes, so a kind whose runs take minutes, such as a render, never reaches it: for those, `MedusaJobsGivenUp` is the alert, or a copy of the rule with a longer window.
- **Traffic floors.** The error and latency rules ignore less than one request every 10 seconds, so a quiet API does not page for one failed request. An API that is always quiet needs a lower floor.

`MedusaJobsGivenUp` fires for the 15 minutes after a job is given up and then ends, while the job stays failed until someone retries or deletes it. The "Failed" panel shows how many are waiting. It compares two counts, so it misses a job given up in the same 15 minutes in which someone retried as many: the count did not grow. It rides over scrapes missed for up to 10 minutes; after a longer gap it can fire once for failed jobs that were already there.

`MedusaQueueAgeHigh` needs a worker that reports. If the workers of one queue are down and others run, it fires for that queue; if all are down, `MedusaWorkerDown` does.

It also fires for jobs that wait for their concurrency key (`queue.ConcurrencyKey`): they are due, and the queue counts them as ready. A provider that takes four calls at a time and gets more work than that for five minutes pages like a queue nobody serves. The queue admin tells the two apart: its depth per kind shows a backlog in the kinds that share the key only, while "Runs by outcome" shows the workers running.

Not covered by these rules, because it depends on how you deploy: an API replica that is down, restarts, memory, and the database itself.

## Check the rules after changing them

```sh
docker run --rm -v "$PWD/ops/prometheus:/rules:ro" -w /rules --entrypoint promtool prom/prometheus:v3.5.0 test rules alerts_test.yaml
```

CI runs the same command, and `promtool check rules`. A test of the core (`metrics/ops_test.go`) fails when a dashboard or a rule reads a metric the code does not export, or when a metric is read by none of them.
