---
id: metrics
title: Metrics & Observability
---
## Observability

This section covers how to gather more detailed statistics about Gatekeeper's query performance. This can be helpful in diagnosing situations such as identifying a constraint template with a long execution time. Statistics are written to Gatekeeper's stdout logs.

### Logging Constraint Execution Stats

- set `--log-stats-audit`. This flag enables logging the stats for the audit process.

- set `--log-stats-admission`. This flag enables logging the stats for the admission review process.

#### Example Log Line

To see how long it takes to review a constraint kind at admission time, enable the `--log-stats-admission` flag and watch the logs for a constraint kind `K8sRequiredLabels`,  for example:

```json
{
  "level": "info",
  "ts": 1683692576.9093642,
  "logger": "webhook",
  "msg": "admission review request stats",
  "hookType": "validation",
  "process": "admission",
  "event_type": "review_response_stats",
  "resource_group": "",
  "resource_api_version": "v1",
  "resource_kind": "Namespace",
  "resource_namespace": "",
  "request_username": "kubernetes-admin",
  "execution_stats": [
    {
      "scope": "template",
      "statsFor": "K8sRequiredLabels",
      "stats": [
        {
          "name": "templateRunTimeNS",
          "value": 762561,
          "source": {
            "type": "engine",
            "value": "Rego"
          },
          "description": "the number of nanoseconds it took to evaluate all constraints for a template"
        },
        {
          "name": "constraintCount",
          "value": 1,
          "source": {
            "type": "engine",
            "value": "Rego"
          },
          "description": "the number of constraints that were evaluated for the given constraint kind"
        }
      ],
      "labels": [
        {
          "name": "TracingEnabled",
          "value": false
        },
        {
          "name": "PrintEnabled",
          "value": false
        },
        {
          "name": "target",
          "value": "admission.k8s.gatekeeper.sh"
        }
      ]
    }
  ]
}
```

In the excerpt above, notice `templateRunTimeNS` and `constraintCount`. The former indicates the time it takes to evaluate the number of constraints of kind `K8sRequiredLabels`, while the latter surfaces how many such constraints were evaluated for this template. Labels provide additional information about the execution environment setup, like whether tracing was enabled (`TraceEnabled`).

#### Caveats

The additional log volume from enabling the stats logging can be quite high.
## Metrics

> If you are using a Prometheus client library, for counter metrics, the _total suffix is recommended and sometimes automatically appended by client libraries to indicate that the metric represents a cumulative total.

Below are the list of metrics provided by Gatekeeper:

### Constraint

- Name: `gatekeeper_constraints`

    Description: `Current number of known constraints`

    Tags:

    - `enforcement_action`: [`deny`, `dryrun`, `warn`]

    - `status`: [`active`, `error`]

    Aggregation: `LastValue`

### Constraint Template

- Name: `gatekeeper_constraint_templates`

    Description: `Number of observed constraint templates`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `LastValue`

- Name: `gatekeeper_constraint_template_ingestion_count`

    Description: `Total number of constraint template ingestion actions`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Count`

- Name: `gatekeeper_constraint_template_ingestion_duration_seconds`

    Description: `Distribution of how long it took to ingest a constraint template in seconds`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Distribution`

- Name: `gatekeeper_constraint_templates_with_cel`

    Description: `Number of constraint templates with CEL engine`

    Aggregation: `LastValue`

### ValidatingAdmissionPolicy

- Name: `gatekeeper_validating_admission_policies`

    Description: `Number of ValidatingAdmissionPolicy resources by generation status`

    Tags:

    - `status`: [`active`, `error`] (active = successfully generated, error = generation failed)

    Aggregation: `LastValue`

- Name: `gatekeeper_validating_admission_policies_for_constraints`

    Description: `Number of per-Constraint ValidatingAdmissionPolicy resources by generation status`

    Reports policies generated in `constraint` mode. The `gatekeeper_validating_admission_policies` metric reports shared policies generated in `template` mode.

    Tags:

    - `status`: [`active`, `error`] (active = successfully generated, error = generation failed)

    Aggregation: `LastValue`

- Name: `gatekeeper_validating_admission_policy_bindings`

    Description: `Number of ValidatingAdmissionPolicyBinding resources by generation status`

    Tags:

    - `status`: [`active`, `error`] (active = successfully generated, error = generation failed)

    Aggregation: `LastValue`

### Expansion Template

- Name: `gatekeeper_expansion_templates`

  Description: `Number of observed expansion templates`

  Tags:

  - `status`: [`active`, `error`]

  Aggregation: `LastValue`

### Webhook

- Name: `gatekeeper_validation_request_count`

    Description: `The number of requests that are routed to validation webhook`

    Tags:

    - `admission_status`: [`allow`, `deny`]

    - `admission_dryrun`: [`true`, `false`]

    Aggregation: `Count`

- Name: `gatekeeper_validation_request_duration_seconds`

    Description: `The validation webhook response time in seconds`

    Tags:

    - `admission_status`: [`allow`, `deny`]

    Aggregation: `Distribution`

- Name: `gatekeeper_mutation_request_count `

    Description: `The number of requests that are routed to mutation webhook`

    Tags:

    - `admission_status`: [`allow`, `deny`]

    Aggregation: `Count`

- Name: `gatekeeper_mutation_request_duration_seconds`

    Description: `The mutation webhook response time in seconds`

    Tags:

    - `admission_status`: [`allow`, `deny`]

    Aggregation: `Distribution`

- Name: `gatekeeper_admission_export_queued_count`

    Description: `Total admission violations queued for export`

    Aggregation: `Count`

- Name: `gatekeeper_admission_export_queue_full_count`

    Description: `Total admission violation exports dropped because the message-count or byte queue limit was reached`

    Aggregation: `Count`

- Name: `gatekeeper_admission_export_published_count`

    Description: `Total admission violations successfully exported`

    Aggregation: `Count`

- Name: `gatekeeper_admission_export_publish_error_count`

    Description: `Total admission violation export publish errors`

    Aggregation: `Count`

- Name: `gatekeeper_admission_export_dropped_count`

    Description: `Total admission violation exports dropped before publishing`

    Tags:

    - `reason`: [`marshal_error`, `message_too_large`, `queue_bytes_full`, `queue_full`, `shutdown`]

    Aggregation: `Count`

- Name: `gatekeeper_admission_export_queue_depth`

    Description: `Current number of admission violations waiting for export`

    Aggregation: `LastValue`

- Name: `gatekeeper_admission_export_queue_bytes`

    Description: `Current encoded size in bytes of admission violations waiting for export`

    Aggregation: `LastValue`

### Audit

- Name: `gatekeeper_violations`

    Description: `Total number of audited violations`

    Tags:

    - `enforcement_action`: [`deny`, `dryrun`, `warn`]

    Aggregation: `LastValue`

- Name: `gatekeeper_audit_duration_seconds`

    Description: `Latency of audit operation in seconds`

    Aggregation: `Distribution`

- Name: `gatekeeper_audit_last_run_time`

    Description: `Timestamp of last audit run starting time`

    Aggregation: `LastValue`

- Name: `gatekeeper_audit_last_run_end_time`

    Description: `Timestamp of last audit run ending time`

    Aggregation: `LastValue`

### Export

`gatekeeper_export_connection_state` is reported by pods that export violations: audit pods with `--enable-violation-export` (default `true`) and webhook pods with `--enable-admission-violation-export=true`. The audit export counters below are reported by audit pods only. A pod with export disabled reports none of these metrics. Admission export metrics are listed under [Webhook](#webhook).

- Name: `gatekeeper_export_connection_state`

    Description: `State of the export connection configured for this pod, by state`

    Tags:

    - `state`: [`unknown`, `not_configured`, `ready`, `error`]

    Aggregation: `LastValue`

    The current state is `1` and the others are `0`. `unknown` lasts until the first reconcile after startup. `not_configured` means no `Connection` named by `--audit-connection` exists, which is normal until you create one. `ready` means the `Connection` is set up. `error` means the latest `Connection` change failed; see the `Connection` status. If an earlier configuration worked, export keeps using it until a change succeeds.

- Name: `gatekeeper_audit_export_published_count`

    Description: `Number of audit messages exported, including run start and end markers`

    Aggregation: `Count`

- Name: `gatekeeper_audit_export_publish_error_count`

    Description: `Number of audit messages that failed to export`

    Aggregation: `Count`

### Mutation

- Name: `gatekeeper_mutator_ingestion_count`

    Description: `Total number of Mutator ingestion actions`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Count`

- Name: `gatekeeper_mutator_ingestion_duration_seconds`

    Description: `The distribution of Mutator ingestion durations`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Distribution`

- Name: `gatekeeper_mutators`

    Description: `The current number of Mutator objects`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Count`

- Name: `gatekeeper_mutator_conflicting_count`

    Description: `The current number of conflicting Mutator objects`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `Count`

### Sync

- Name: `gatekeeper_sync`

    Description: `Total number of resources of each kind being cached`

    Tags:

    - `status`: [`active`, `error`]

    - `kind` (examples, `pod`, `namespace`, ...)

    Aggregation: `LastValue`

- Name: `gatekeeper_sync_duration_seconds`

    Description: `Latency of sync operation in seconds`

    Aggregation: `Distribution`

- Name: `gatekeeper_sync_last_run_time`

    Description: `Timestamp of last sync operation`

    Aggregation: `LastValue`

### Watch

- Name: `gatekeeper_watch_manager_watched_gvk`

    Description: `Total number of watched GroupVersionKinds`

    Aggregation: `LastValue`

- Name: `gatekeeper_watch_manager_intended_watch_gvk`

    Description: `Total number of GroupVersionKinds with a registered watch intent`

    Aggregation: `LastValue`

### External Data

- Name: `gatekeeper_providers`

    Description: `Number of external data providers by status`

    Tags:

    - `status`: [`active`, `error`]

    Aggregation: `LastValue`

- Name: `gatekeeper_provider_error_count`

    Description: `Incremental counter for all provider errors occurring over time`

    Aggregation: `Count`

## Metric Backends

This section covers how to configure different metric backends to export the metrics. 

- set `--metrics-backend`. Backend used for metrics. e.g. prometheus, stackdriver, opentelemetry. This flag can be declared more than once. Omitting will default to supporting prometheus.

### Prometheus

Gatekeeper exposes Prometheus metrics by default on port `8888` at the `/metrics` path. You can configure a Prometheus instance to scrape this endpoint. This is the default exporter.

Use `--prometheus-port` to change the port and `--prometheus-bind-address` to select the local address. By default the exporter listens on all interfaces. To restrict access to the Pod's loopback interface, set `--prometheus-bind-address=127.0.0.1` (IPv4) or `--prometheus-bind-address=::1` (IPv6). A collector in the same Pod can then scrape the endpoint, while a Prometheus server in another Pod cannot scrape it via the Gatekeeper Pod IP or a Service.

With Helm, set `prometheusBindAddress` to apply the address to both the audit and controller-manager Pods. Each keeps its own configured metrics port.

### OpenTelemetry

Gatekeeper can be configured to export metrics to an OpenTelemetry collector. This is useful for integrating with a variety of observability backends that support OpenTelemetry.

- set `--otlp-endpoint`. OpenTelemetry exporter endpoint (HTTP exporter only).

- set `--otlp-metric-interval`. Interval to read metrics for OpenTelemetry exporter. Defaulted to 10 secs if unspecified.

### Stackdriver

Gatekeeper can be configured to export metrics to Google Cloud's operations suite (formerly Stackdriver). This allows for monitoring Gatekeeper's performance and behavior within the Google Cloud ecosystem.

- set `--stackdriver-only-when-available`. Only attempt to start the stackdriver exporter if credentials are available.

- set `--stackdriver-metric-interval`. Interval to read metrics for stackdriver exporter. Defaulted to 10 secs if unspecified.
