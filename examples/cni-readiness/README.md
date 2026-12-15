# CNI Readiness Example (Calico)

This example demonstrates how to use the Node Readiness Controller to ensure nodes are only marked ready for workloads after the CNI (Calico) has fully initialized.

### How it works:
1. Nodes join with a `readiness.k8s.io/NetworkReady=pending:NoSchedule` taint.
2. A lightweight DaemonSet (`cni-reporter-ds.yaml`)
   monitors Calico's health endpoint (`localhost:9099/readiness`) and updates a
   node condition `projectcalico.org/CalicoReady`.
3. The `NodeReadinessRule` (`network-readiness-rule.yaml`) instructs the controller to remove the startup taint once the `projectcalico.org/CalicoReady` condition becomes `True`.
4. The reporter is deployed with `hostNetwork: true` to reach Calico's local health endpoint.
5. The reporter uses a dedicated ServiceAccount (`cni-reporter`) with constrained node impersonation (KEP-5284, requires Kubernetes v1.35+) so each DaemonSet pod can only update its own node's status (`IMPERSONATE_NODE=true`). See `docs/book/src/operations/security.md` for details.
6. The reporter exposes Prometheus metrics on port `9445` (`/metrics`). An optional `PodMonitor` (`cni-reporter-podmonitor.yaml`) is included for prometheus-operator users and can be applied separately with `kubectl apply -f cni-reporter-podmonitor.yaml`. Since the DaemonSet runs with `hostNetwork: true`, the metrics endpoint is exposed on the host network, not just inside the cluster.