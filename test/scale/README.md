# Node Readiness Controller Scale Performance Testing

This directory contains the scale performance testing suite for the `node-readiness-controller`. It uses the Kubernetes [KWOK (Kubernetes WithOut Kubelet)](https://kwok.sigs.k8s.io/) cluster simulator to spin up thousands of mock nodes and measure controller performance, throughput, memory footprints, and workqueue latency under heavy load.

---

## How It Works

During execution, the scale suite performs the following lifecycle:
1. **Pre-flight process cleanup**: Removes any existing KWOK cluster and stale controller manager processes left over from a previous run. This relies on Unix process tools, native Windows is not supported.
2. **Cluster Provisioning**: Automatically provisions a simulated KWOK cluster in the background using `kwokctl`.
3. **Controller Startup**: Compiles the latest manager binary and starts it in the background targeting the KWOK cluster API server.
4. **Scraper Registry**: Registers a metrics scraper targeting the controller's `/metrics` endpoint and spins up a local Prometheus scraper instance on the configured port with a `1s` scrape interval.
5. **Phase Execution**:
    *   **Tainting (Add) Phase**: Registers the `NodeReadinessRule` and triggers status transitions to `false`, measuring how fast the controller applies taints across all nodes.
    *   **Untainting Phase**: Simulates status transitions to `true` (ready), measuring how fast the controller removes taints across all nodes.
6. **Telemetry Report**: Queries the active Prometheus instance (calculating reconcile latencies, workqueue durations, custom node readiness counters, CPU rates, and memory peaks) and writes the results to the artifacts directory using Go's `text/template` engine.
7. **Clean Teardown**: Gracefully deletes the KWOK cluster, stops Prometheus, and cleans up the controller manager process (unless `SKIP_TEARDOWN=true` is set).

---

## Configuration Parameters

All scale parameters are configurable via shell environment variables passed directly to `make test-scale`.

| Variable | Default | Description |
| :--- | :--- | :--- |
| `KWOKCTL_VERSION` | `v0.8.0` | Target KWOK cluster simulator release version to download and execute. |
| `NODE_COUNT` | `1000` | The total number of simulated nodes to register. |
| `RULE_COUNT` | `1` | Number of `NodeReadinessRule`s to create (1 to 10). Each rule has its own condition and taint, so every node ends up with this many taints. |
| `NODE_CONCURRENT_RECONCILES` | `1` | Number of concurrent worker threads allocated to the Node controller. |
| `RULE_CONCURRENT_RECONCILES` | `1` | Number of concurrent worker threads allocated to the NodeReadinessRule controller. |
| `KUBE_API_QPS` | `-1` | The QPS limit for the controller's Kubernetes API client (disabled by default). |
| `KUBE_API_BURST` | `-1` | The Burst limit for the controller's Kubernetes API client (disabled by default). |
| `DISABLE_QPS_LIMITS` | `false` | Disable API Server write rate throttling inside the KWOK cluster. |
| `NODE_LEASE_DURATION_SECONDS` | `40` | The duration of the node lease lease window configured in KWOK. |
| `CONTROLLER_METRICS_PORT` | `8080` | Port for the controller's metrics endpoint. |
| `PROMETHEUS_PORT` | `9090` | Port for the local Prometheus instance. |
| `ARTIFACTS` | `test/scale/artifacts/` | Directory where test logs and reports are saved (populated by Prow for SpyGlass). |
| `KUBECONFIG` | `$HOME/.kube/config` | Kubeconfig used by the test, `kubectl` and the controller. |
| `SKIP_TEARDOWN` | `false` | If set to `true`, keeps the simulated nodes active, and the KWOK cluster/Prometheus instance running after the test finishes. |
| `ENFORCEMENT_MODE` | `continuous` | Enforcement mode of the test rules (e.g. `continuous`, `bootstrap-only`). |
| `KWOK_RUNTIME` | `binary` | Cluster runtime mode configured for `kwokctl` (e.g. `binary`, `kind`). |
| `JUNIT_REPORT` | `false` | If set to `true`, generates a JUnit XML report (`junit_scalability_report.xml`) with metric properties for TestGrid graph view. |

---

## Usage Examples

Run all commands from the root directory of the repository.

### 1. Default Scale Test (1000 Nodes)
Runs the validation test with default QPS/concurrency settings:
```bash
make test-scale
```

### 2. Custom Validation Test (100 Nodes, 10 Workers)
```bash
NODE_COUNT=100 NODE_CONCURRENT_RECONCILES=10 make test-scale
```

### 3. Tuned High Scale Test (1000 Nodes)
Runs a tuned high-scale configuration with increased concurrency and API server QPS limits:
```bash
NODE_COUNT=1000 NODE_CONCURRENT_RECONCILES=50 KUBE_API_QPS=500 KUBE_API_BURST=1000 DISABLE_QPS_LIMITS=true NODE_LEASE_DURATION_SECONDS=400 make test-scale
```

### 4. Multiple Rules (100 Nodes, 10 Rules)
```bash
NODE_COUNT=100 RULE_COUNT=10 make test-scale
```

---

## Output Artifacts

Upon a successful test run, output files are populated in the configured `ARTIFACTS` directory:

*   **`scalability_report.md`**: A detailed Markdown report capturing phase durations, P50/P90/P99 latency histograms, workqueue metrics, custom controller metrics (taint operations, rule evaluation durations, condition failures), and CPU/memory peaks.
*   **`scalability_report.json`**: A structured JSON export of all scale test metrics grouped into categorized primitive types (`latencies`, `resources`, `workqueue`, `operations`) for automated processing and CI benchmarks.
*   **`junit_scalability_report.xml`**: *(Optional, when `JUNIT_REPORT=true`)* A JUnit XML report with phase test cases and custom metric properties for TestGrid graph view. Test case names end in `.<N>rules` when `RULE_COUNT` is greater than 1.
*   **`controller.log`**: Standard output logs generated by the controller manager daemon during execution.

## Further Exploration

By using `SKIP_TEARDOWN=true`, it is possible to access Prometheus's Web Dashboard at `localhost:9090` (or specified port) and query the database using PromQL.

> [!IMPORTANT]
> Skipping teardown requires deleting the KWOK cluster and finishing the controller process manually.