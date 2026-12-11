# Headlamp plugin

A node can report `Ready=True` while a readiness rule still holds a `NoSchedule` taint. The Node Readiness Controller plugin for Headlamp displays rule configuration, managed taints, and controller-reported status. With NodeReadinessEvaluation (NRE) support, it also shows which conditions are holding an individual node's readiness taints.

## Feature availability

The published plugin `0.1.0-alpha` supports the Readiness Rules list, rule details, and dry-run results. The Overview with controller health, Node Evaluations, and native Node Readiness Lifecycle walkthroughs below describe the newer plugin source and are not included in that release. Installing `0.1.0-alpha` from the catalog does not enable those views.

The NRE walkthrough also requires controller support for publishing evaluations (added on `main` after `v0.6.0`). Until matching controller and plugin releases are published, deploy both the controller and the plugin from `main` (see [Prerequisites](#prerequisites) and [Installation](#installation) below). The scale results and UI limits below come from the development branch in [plugin PR #1618](https://github.com/headlamp-k8s/plugins/pull/1618); they do not describe the published `0.1.0-alpha` plugin.

## Prerequisites

Use Headlamp 0.41 or newer and [install the controller](../user-guide/installation.md) in the cluster you want to inspect.

For per-node views (**Node Evaluations** and **Native Node details**), the cluster also needs the `NodeReadinessEvaluation` CRD and a controller running with `--enable-node-readiness-evaluation` (available on `main`, after `v0.6.0`). Until a release includes NRE, build and deploy the controller from source (replace `<registry/image>`, `<tag>`, and `<name>`, and use the same `IMG_PREFIX` and `IMG_TAG` values across build, load, and deploy):

```sh
git clone https://github.com/kubernetes-sigs/node-readiness-controller.git
cd node-readiness-controller
make install
make docker-build IMG_PREFIX=<registry/image> IMG_TAG=<tag>
# Push the image to your registry (or run: make kind-load KIND_CLUSTER=<name> IMG_PREFIX=<registry/image> IMG_TAG=<tag>), then deploy (config/manager/manager.yaml sets --enable-node-readiness-evaluation=true):
make deploy IMG_PREFIX=<registry/image> IMG_TAG=<tag>
```

For local host testing against an active kubeconfig, run `make install` and then `go run ./cmd/main.go --enable-node-readiness-evaluation` (see the [E2E Kind setup guide](https://github.com/kubernetes-sigs/node-readiness-controller/blob/main/docs/TEST_README.md)). Headlamp displays the status published by the controller.

The signed-in user's Kubernetes permissions determine which views are available. The plugin uses read access (`get`, `list`, and `watch`) to the following resources:

| View | Resources |
| --- | --- |
| Overview and Readiness Rules | `nodereadinessrules.readiness.node.x-k8s.io` (cluster-scoped) |
| Node Evaluations | `nodereadinessevaluations.readiness.node.x-k8s.io` (cluster-scoped); optional `get` on core `nodes` for node links |
| Native Node details | Core `nodes` and `nodereadinessevaluations.readiness.node.x-k8s.io` (cluster-scoped) |
| Controller health on Overview | Optional access to list and watch `leases.coordination.k8s.io` and `deployments.apps` across namespaces for controller health detection |

Lease access is recommended for HA deployments with leader election enabled: the controller badge uses Lease renewals to identify an active leader. Deployment readiness is a fallback and does not establish whether a leader is renewing its Lease.

## Installation

### Headlamp Desktop

Open **Plugin Catalog** and search for **Node Readiness Controller** (`@headlamp-k8s/node-readiness-controller`). Check the release's supported features, select **Install**, and reload Headlamp. In `0.1.0-alpha`, open **Readiness Rules** under **Node Readiness** in your cluster sidebar. See the [Desktop catalog instructions](https://headlamp.dev/docs/latest/installation/desktop/plugins-install-desktop/).

### In-cluster Headlamp

For Headlamp deployed with Helm, administrators can install published plugins with the chart's plugin-manager sidecar. Add the following to your existing Headlamp values file, preserving any other configured plugins:

```yaml
config:
  watchPlugins: true
pluginsManager:
  enabled: true
  configContent: |
    plugins:
      - name: node-readiness-controller
        source: https://artifacthub.io/packages/headlamp/headlamp-plugins/headlamp_node_readiness_controller
        version: 0.1.0-alpha
```

Apply the values through your usual Helm upgrade workflow for the existing release and namespace, then reload Headlamp in the browser. This installs the rule views supported by `0.1.0-alpha`; it does not install the NRC controller or add NRE support. See Headlamp's [in-cluster plugin management guide](https://headlamp.dev/docs/latest/installation/in-cluster/#plugin-management) for chart configuration.

To deploy a source build, build a plugin image using the [plugins repository Dockerfile](https://github.com/headlamp-k8s/plugins/blob/main/Dockerfile) with `--build-arg PLUGIN=node-readiness-controller`, and publish it to your organization's registry. Use an init container to copy its `/plugins` contents into a shared volume mounted at Headlamp's plugin directory (normally `/headlamp/plugins`). Headlamp's [plugin deployment guide](https://headlamp.dev/docs/latest/development/plugins/building/#plugins-in-headlamp-deployments) provides the Deployment example. Use the image you built in that example and pin the source revision and image tag used by your deployment.

### Build from source for Desktop

To use the views available in the [plugin source](https://github.com/headlamp-k8s/plugins/tree/main/node-readiness-controller), install Git, Node.js and npm, then run:

```sh
git clone https://github.com/headlamp-k8s/plugins.git
cd plugins/node-readiness-controller
npm install
npm run build
npm run package
```

Extract the generated archive into Headlamp's plugins directory and reload the app. The [manual installation guide](https://headlamp.dev/docs/latest/development/plugins/building/) gives the directory for each platform. For local development, run `npm start` from the plugin directory to rebuild as you edit.

## Inspect cluster readiness

### Overview

Open **Node Readiness → Overview**. The controller badge uses the leader-election Lease when available and can fall back to Deployment health. If the badge is inconclusive, check your access to those resources. The summary cards count **rules**: open a rule requiring attention to identify the affected nodes.

![Overview showing the Active (Leader) badge and rules with taints, evaluation errors, or pending sync.](images/readiness-overview.png)

### Readiness Rules

Open **Readiness Rules** and select a rule to inspect its node selector, managed taint, enforcement mode, and required conditions.

![Readiness Rules table showing rule status and enforcement mode, including a dry-run rule.](images/readiness-rules.png)

For a rule with `spec.dryRun: true`, look for the **Dry-Run Simulation** row in the rule's details, below **Last Evaluated At**. It appears automatically and displays the controller's reported affected-node count and predicted taint additions and removals. If results have not been published, it shows **Pending simulation**. The controller leaves node taints untouched in dry-run mode.

![Dry-run rule details showing the Dry-Run Simulation row, affected-node count, predicted taint additions and removals, and risky operations.](images/dry-run-simulation.png)

This screenshot uses sample simulation data and shows the rule-details layout available in `0.1.0-alpha`.

### Node Evaluations

This view requires NRE support in both the controller and plugin, as described above.

Select a worker under **Node Evaluations** and expand the rule responsible for an active taint. In **Readiness Conditions Breakdown**, compare the observed status with the required status. Here, `kwok-node-0` reports `network.k8s.io/CalicoReady=False`, but the rule requires `True`. **Visit rule** opens the policy behind that decision.

![Expanded calico-cni-ready evaluation showing the active NoSchedule taint and the False condition that must become True.](images/rule-condition-blocked.png)

### Native Node details

Open **Nodes**, select a node, and scroll to **Node Readiness Lifecycle** above **Events**. This extension requires NRE support in the controller and plugin. It lists the active NRC taints and evaluated rules. Choose **View Full Evaluation** to inspect the condition breakdown. If the section is absent, check that the controller has published an evaluation for this node and that your account can read it.

![Node Readiness Lifecycle for kwok-node-0 showing one unsatisfied rule out of six, an active NoSchedule taint, and the View Full Evaluation button.](images/node-lifecycle.png)

## Tested scale and limits

<!-- After headlamp-k8s/plugins#1618 merges, link to node-readiness-controller/docs/scale-testing.md on main. -->

The [plugin benchmark report and results](https://github.com/headlamp-k8s/plugins/pull/1618) describe development-branch measurements with Headlamp 0.45.0. The test cluster had three Kind container nodes (one control-plane and two workers), plus KWOK-simulated workers. The worker counts below refer to those simulated workers, not physical machines or workload-running kubelets.

| Scenario | Observed result |
| --- | --- |
| Live controller, 20 rules per simulated worker | All 100 KWOK workers reconciled. At 500, 485 completed before write conflicts and timeouts on the single-control-plane test cluster. |
| Seeded evaluations, 20 rules per simulated worker | With the controller paused, the Evaluations UI was measured through 1,500 KWOK workers. In the verified repeat, cold navigation to the list took a median 7.82 seconds across three runs. The browser fetched 34.73 MiB of decoded evaluation data and rendered 15 table rows. |
| 100 rules on one simulated worker | The **Node Evaluations detail page** defaults to 25 rules per page when there are more than 25 rules. The native **Node Readiness Lifecycle** section uses a separate table with 10, 25, or 50 rows per page. Both detail views show up to five active taint chips; the Evaluations list shows two per row, with an overflow chip for the rest. |

The cold-navigation timer starts immediately before browser navigation and stops when the list has visible rows and its pagination reports at least the expected worker count. Each run uses a fresh browser context with HTTP caching disabled. The 7.82 seconds includes application loading, data fetching and processing, rendering, and the harness's readiness check. The measurement does not separate network time from rendering time, so it does not establish which contributes most.

The 1,500-worker result measures browser behavior with seeded data. The largest completed run with the controller actively reconciling used 100 KWOK-simulated workers. These results do not establish capacity for a production cluster of 1,500 real workers. See the [plugin design](https://github.com/kubernetes-sigs/node-readiness-controller/blob/main/docs/headlamp-plugin-design.md) for the relationship between rule, evaluation, and controller-health views.
