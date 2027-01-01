# GPU faults and workload sessions

Combine faults on a single GPU, interrupt one xGMI link, or simulate multiple workloads sharing compute and VRAM. The agent holds this state in memory. Restarting the agent clears it. These controls simulate readings and device availability. They do not execute kernels, allocate Kubernetes devices, evict pods or revoke claims.

## Try the development version

The published v0.2.9 image predates these controls. Use the [quick start](../../README.md#quick-start) to create an isolated CPU-only kind cluster named `amd-mock`. For the install step, build this checkout and use the local chart. From the repository root with Docker and kind, run the following commands.

```bash
docker build -t amd-gpu-mock:controls .
kind load docker-image amd-gpu-mock:controls --name amd-mock
helm upgrade --install amd-gpu-mock deployments/helm/amd-gpu-mock \
  -n amd-mock --create-namespace \
  --set image.repository=amd-gpu-mock,image.tag=controls,image.pullPolicy=Never
kubectl -n amd-mock rollout status ds/amd-gpu-mock
```

Open [the dashboard](http://localhost:8080) and choose **Faults & sessions** on GPU 0. Start a session named `training-job` with 40% compute and 32768 MiB. Add 60% power throttling for 30 seconds, then add a link fault to GPU 1 for 60 seconds. The power and graphics clock recover first. Both GPUs show the link outage until it expires or you clear it from either end. Stop the session to release its share.

Every API call addresses one node agent. In a multi-node cluster, target the desired agent pod directly, for example with `kubectl -n amd-mock port-forward pod/<agent-pod> 18080:8080`. A load-balanced service could send the next request to a different node. The dashboard and API have no authentication. Keep them on a trusted test network.

## Set and clear faults

Use the GPU index from `GET /api/gpus`. Each PUT replaces the selected effect and restarts its timer. Other effects and named sessions remain active. An omitted or zero `durationSeconds` keeps the effect until cleared. A positive duration is an integer up to 604800 seconds (seven days). The agent checks deadlines once per second. Timed entries include a UTC `expiresAt`. Dashboard countdowns use your browser clock.

```bash
api=http://localhost:8080/api
gpu=$api/gpus/0

curl -fsS -X PUT "$gpu/faults/throttling" -H 'Content-Type: application/json' \
  -d '{"reason":"power","limitPercent":60,"durationSeconds":30}'
curl -fsS -X PUT "$gpu/faults/memory" -H 'Content-Type: application/json' \
  -d '{"retiredPages":10,"pendingPages":2}'
curl -fsS -X PUT "$gpu/faults/interconnect" -H 'Content-Type: application/json' \
  -d '{"peerGPU":1,"state":"down","durationSeconds":60}'
curl -fsS "$gpu/faults"
curl -fsS "$api/gpus/1/faults"

curl -fsS -X DELETE "$gpu/faults/interconnect?peerGPU=1"
curl -fsS -X DELETE "$gpu/faults/memory"
curl -fsS -X DELETE "$gpu/faults/throttling"
```

| PUT suffix under `/api/gpus/{id}/faults/` | Body fields in addition to the optional duration | Effect |
|---|---|---|
| `throttling` | `reason` is `power` or `thermal`. `limitPercent` is 1–99. | Scales each power and GFX clock sample to this percentage. The reason labels the cause. |
| `memory` | Nonnegative `retiredPages` and `pendingPages`, totaling 1–4096 | Reports simulated page records. VRAM capacity stays fixed. |
| `interconnect` | `peerGPU` and `state` of `down` or `up` | Changes one bidirectional link. Use `up` without a timer to restore it. Peers must have different PCI addresses. |
| `overheat` | Use `{}` for a persistent fault | Holds the edge at 105°C. |
| `ecc-error` | Use `{}` for a persistent fault | Reports one uncorrectable error. |
| `crash` | Use `{}` for a persistent fault | Removes the mock binding and zeroes power, activity, clocks and temperature. Existing sessions keep their reservations and timers. |

DELETE the same resource to clear it. Include `?peerGPU=N` for a link. To see every active fault, read `faults` on the GPU or GET the faults collection. The summary `status` uses the first applicable value in this order — `crashed`, `overheating`, `ecc_error`, `degraded`, `healthy`.

The original POST actions remain available. Crash, Overheat and ECC Error toggle independently and accept `durationSeconds` as a query parameter. **Recover** clears all faults on this GPU, including its failed peer links, and resets manual load. **Idle** clears manual load. Both preserve named sessions. Use the resource endpoints when retrying a request should never toggle a fault off. The generic GPU PATCH and PUT routes accept numeric telemetry only. Use the dedicated routes for faults and sessions.

## Share a GPU between workloads

Session names are unique per GPU and serve as IDs. Use lowercase DNS labels of up to 63 characters. Reserve at least one of compute or memory. The sum of all sessions must fit within 100% compute and the device's available MiB after baseline usage. Each GPU accepts up to 128 sessions. Clear manual Busy before starting a session. A crashed GPU rejects new sessions.

```bash
gpu=http://localhost:8080/api/gpus/0
curl -fsS "$gpu/sessions" -H 'Content-Type: application/json' \
  -d '{"name":"training-job","computePercent":40,"memoryMiB":32768}'
curl -fsS "$gpu/sessions" -H 'Content-Type: application/json' \
  -d '{"name":"inference","computePercent":25,"memoryMiB":8192,"durationSeconds":120}'
curl -fsS "$gpu/sessions"
curl -fsS -X DELETE "$gpu/sessions/training-job"
```

While both are active, the GPU reports 65% utilization and 40960 MiB above baseline. Deleting the first leaves 25% and 8192 MiB until the second expires. The session duration follows the fault timer rules. GET returns a map keyed by name. Successful mutations return the updated GPU, with HTTP 201 for a new session and 200 otherwise.

A malformed request returns 400, an unknown device or missing session returns 404, and capacity or state conflicts return 409. A publication failure returns 500 after the in-memory change. Inspect the GPU before retrying because the agent retries writes on its next tick.

## Associate a Kubernetes pod

Add `namespace` and `pod` together, with an optional `container`. By default these are caller-supplied labels with `verified: false`. They appear in the dashboard, API and agent metrics. Use a timer or a DELETE to clean up labeled sessions.

For lifecycle tracking, choose **one existing workload namespace**. After installing the development version, enable tracking for that namespace.

```bash
helm upgrade amd-gpu-mock deployments/helm/amd-gpu-mock -n amd-mock \
  --reuse-values --set sessions.podNamespace=training
kubectl -n amd-mock rollout status ds/amd-gpu-mock
```

The chart creates a service account and grants only `get` on pods in the chosen namespace. Changing the setting rolls the agents and resets simulation state. With a pod named `worker-0` and a container named `train` on this agent's node, create a session.

```bash
curl -fsS http://localhost:8080/api/gpus/0/sessions -H 'Content-Type: application/json' \
  -d '{"name":"worker","computePercent":50,"memoryMiB":4096,"namespace":"training","pod":"worker-0","container":"train"}'
```

The agent verifies placement, a nonterminal pod, and the optional regular container name. It records the pod UID and returns `verified: true`. This verifies pod identity only. The caller chooses the GPU and load. Kubernetes allocation and exporter attribution remain separate.

Every 15 seconds the agent checks for deletion, termination, completion, failure or a changed UID and releases the associated sessions. A lookup failure during creation returns 503. Transient errors during polling preserve reservations. Sessions without pod labels remain available with tracking enabled. To disable verification, repeat the upgrade with `--set-string sessions.podNamespace=""`.

## Observe the results

Agent `/metrics` includes `gpu_throttle_limit_percent`, `gpu_retired_pages`, `gpu_pending_pages`, `gpu_xgmi_link_up` (per direction), `gpu_active_sessions`, `gpu_session_compute_percent` and `gpu_session_memory_bytes`. Session series include `gpu_id`, `session`, `namespace`, `pod` and `container`. Use bounded session names when scraping long-running demos. The [AMD exporter](telemetry.md) sees existing SMI readings such as utilization, VRAM, power and clock. The new agent metrics require scraping the agent separately.

The staged DRM device directory contains `ras/gpu_vram_bad_pages` with R and P records, `gpu_busy_percent`, `mem_info_vram_used` and hwmon readings. Link failures clear the enabled flag in the corresponding KFD `io_links` entries at both ends. Other links keep their state.

Stop physical sessions and recover faults before entering virtual dashboard partitions. Virtual entries are display-only and cannot bind verified sessions or change physical files. Switching dashboard partition modes discards the virtual state. Fixed startup DPX devices remain separately addressable. Switching a profile resets controls on the affected GPUs.
