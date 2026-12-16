# Auto-Tolerating DaemonSets

This guide describes how to configure and use the `MutatingAdmissionPolicy` based mechanism to automatically inject readiness tolerations into DaemonSets.

## The Problem: Infrastructure DaemonSet Deadlocks

When new nodes register with startup taints (such as `readiness.k8s.io/*`), general application pods cannot be scheduled onto them until the node passes all configured `NodeReadinessRule` checks.

However, critical infrastructure components such as CNI plugins, CSI drivers and log or metric collectors frequently run as DaemonSets and are responsible for bringing the node into a ready state. If these DaemonSets do not tolerate the `readiness.k8s.io/*` taints, they cannot schedule onto the newly registered node, creating an initialization deadlock where the node can never report healthy.

Traditionally, cluster operators had to manually patch tolerations into third-party Helm charts or DaemonSet manifests. With automatic DaemonSet toleration injection, the Kubernetes API server injects missing readiness tolerations dynamically at admission time.

---

## How It Works

The solution leverages Kubernetes native [**MutatingAdmissionPolicy**](https://kubernetes.io/docs/reference/access-authn-authz/mutating-admission-policy/) powered by the Common Expression Language (CEL), eliminating the need to run and maintain a custom mutating webhook server.

1. **Active Taint Synchronization**:
   The Node Readiness Controller continuously monitors active `NodeReadinessRule` resources. It extracts all active `NoSchedule` taint keys starting with `readiness.k8s.io/`, sorts and deduplicates them and syncs them into the `readiness-taints` ConfigMap in the controller namespace under the `taint-keys` data entry.
2. **CEL Policy Evaluation**:
   When any DaemonSet is created or updated, the Kubernetes API server intercepts the object and evaluates the `MutatingAdmissionPolicy`.
3. **Dynamic Toleration Injection**:
   The policy parses the comma-separated taint keys from the parameter ConfigMap. For each key, if the DaemonSet's pod template does not already tolerate it (or does not already have an equivalent wildcard `Exists` toleration), a targeted toleration is appended via JSONPatch:
   ```yaml
   key: readiness.k8s.io/<name>
   operator: Exists
   effect: NoSchedule
   ```

---

## Failure Behavior & Safety Guarantees

Toleration injection is designed to be **fail-safe** and **best-effort**:

- **`failurePolicy: Ignore`**: CEL evaluation errors or policy syntax issues will never reject or block DaemonSet creation or updates.
- **`parameterNotFoundAction: Allow`**: If the `readiness-taints` ConfigMap does not exist or has not yet synced, the mutation is skipped and the DaemonSet is admitted unchanged.
- **Wildcard Prevention**: The CEL expression explicitly filters out empty tokens (`key != ""`), preventing accidental cluster-wide wildcard tolerations (`operator: Exists` with no key) from being generated.
- **Deduplication**: If a DaemonSet already tolerates a specific taint key or has a matching broad toleration, the policy avoids duplicate injection.

---

## Prerequisites & Version Compatibility

> [!IMPORTANT]
> - **Kubernetes 1.30 to 1.35**: Requires the `MutatingAdmissionPolicy` feature gate and `admissionregistration.k8s.io/v1beta1` runtime configuration enabled on the kube-apiserver.
> - **Kubernetes 1.36+**: The `MutatingAdmissionPolicy` API is Generally Available (GA) under `admissionregistration.k8s.io/v1`.

Verify that your cluster's API server supports the policy API:

```bash
kubectl api-versions | grep admissionregistration.k8s.io
```

---

## Deployment Options

### Option 1: Helm Chart (Recommended)

Enable the feature when installing or upgrading the Helm chart:

```bash
helm upgrade --install node-readiness-controller \
  oci://registry.k8s.io/node-readiness-controller/charts/node-readiness-controller \
  --namespace nrr-system --create-namespace \
  --set mutatingAdmissionPolicy.enabled=true
```

#### Configurable Helm Values

| Value | Default | Description |
| :--- | :--- | :--- |
| `mutatingAdmissionPolicy.enabled` | `false` | Enables rendering of the MutatingAdmissionPolicy, Binding, and ConfigMap RBAC. |
| `mutatingAdmissionPolicy.configMapName` | `"readiness-taints"` | Name of the ConfigMap used to synchronize active readiness taints. |
| `mutatingAdmissionPolicy.reinvocationPolicy` | `"Never"` | Reinvocation policy for the mutating admission policy (`Never` or `IfNeeded`). |

---

### Option 2: Kustomize

If deploying the controller using Kustomize manifests:

```bash
kubectl apply -k config/admission-policy
```

> [!NOTE]
> By default, `config/admission-policy/binding.yaml` references the parameter ConfigMap in the `nrr-system` namespace. If you deploy the controller into a custom namespace, ensure `spec.paramRef.namespace` in `config/admission-policy/binding.yaml` matches your custom namespace.

---

## Opting Out Specific DaemonSets

To prevent toleration injection on specific DaemonSets, add the `readiness.k8s.io/auto-tolerate: "false"` annotation to either the DaemonSet metadata or the embedded Pod template metadata. This holds non critical DaemonSets from scheduling until the node's readiness taints are lifted, providing an ordering guarantee after critical readiness components are ready:

```yaml
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: non-critical-daemon
  namespace: kube-system
  annotations:
    readiness.k8s.io/auto-tolerate: "false"
spec:
  # ...
```

---

## Verification

### 1. Check the Synchronized ConfigMap

Inspect the `readiness-taints` ConfigMap to confirm active readiness taints are synchronized:

```bash
kubectl get configmap readiness-taints -n nrr-system -o yaml
```

Example output:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: readiness-taints
  namespace: nrr-system
data:
  taint-keys: readiness.k8s.io/network-not-ready,readiness.k8s.io/storage-driver-not-ready
```

### 2. Verify Toleration Injection on a DaemonSet

Create a test DaemonSet without tolerations:

```bash
kubectl apply -f - <<EOF
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: test-ds
  namespace: default
spec:
  selector:
    matchLabels:
      app: test-ds
  template:
    metadata:
      labels:
        app: test-ds
    spec:
      containers:
      - name: pause
        image: registry.k8s.io/pause:3.9
EOF
```

Check the generated Pod template tolerations:

```bash
kubectl get daemonset test-ds -o jsonpath='{.spec.template.spec.tolerations}' | jq .
```

You will see the active `readiness.k8s.io/*` taints automatically populated in the tolerations list.
