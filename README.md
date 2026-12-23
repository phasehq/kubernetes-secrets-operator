# Phase Kubernetes Operator

### Securely sync secrets and environment variables with Phase in your Kubernetes cluster.

```
           /$$
          | $$
  /$$$$$$ | $$$$$$$   /$$$$$$   /$$$$$$$  /$$$$$$
 /$$__  $$| $$__  $$ |____  $$ /$$_____/ /$$__  $$
| $$  \ $$| $$  \ $$  /$$$$$$$|  $$$$$$ | $$$$$$$$
| $$  | $$| $$  | $$ /$$__  $$ \____  $$| $$_____/
| $$$$$$$/| $$  | $$|  $$$$$$$ /$$$$$$$/|  $$$$$$$
| $$____/ |__/  |__/ \_______/|_______/  \_______/
| $$
|__/
```

## Features

- Automatically sync secrets to your Kubernetes cluster
- End-to-End encryption
- Automatically redeploy deployments when a secret is updated
- Sync secrets based on environment (dev, staging, prod), folders and tags
- Transform secrets via secret processors
- Target Phase apps by exact app ID with `phaseAppId`
- Add labels and annotations to managed Kubernetes Secrets
- Update managed Secrets atomically without a delete/recreate gap

```yaml
metadata:
  annotations:
    secrets.phase.dev/redeploy: "true"
```

## Installation:

### 1. Install the Operator via Helm

Add the Phase Helm repository and update it:

```fish
helm repo add phase https://helm.phase.dev && helm repo update
```

Install the Phase Secrets Operator:

```fish
helm install phase-secrets-operator phase/phase-kubernetes-operator --set image.tag=v3.0.0
```

    It's best practice to specify the version in production environments to avoid
    unintended upgrades. Find available versions on our [GitHub
    releases](https://github.com/phasehq/kubernetes-secrets-operator/releases).

### 2. Create a Service Token Secret in Kubernetes

Securely create a Service Token Secret using `read` (recommended for more security as it avoids writing the token to disk or shell history)

Run this command, paste the Phase Service Token and hit enter:

```fish
read -s TOKEN
kubectl create secret generic phase-service-token \
  --from-literal=token=$TOKEN \
  --type=Opaque \
  --namespace=default
unset TOKEN
```

Alternatively, create it directly using `kubectl`:

```fish
kubectl create secret generic phase-service-token \
  --from-literal=token=<TOKEN> \
  --type=Opaque \
  --namespace=default
```

### 3. Deploy the Phase Secrets Operator CR (Custom Resource)

Create a custom resource file: `phase-secrets-operator-cr.yaml`

```yaml
apiVersion: secrets.phase.dev/v1alpha1
kind: PhaseSecret
metadata:
  name: example-phase-secret
  namespace: default
spec:
  phaseApp: "the-name-of-your-phase-app" # The name of your Phase application
  # phaseAppId: "your-phase-app-id" # OPTIONAL - use an exact app ID instead of name matching
  phaseAppEnv: "prod" # OPTIONAL - The Phase application environment to fetch secrets from
  phaseAppEnvPath: "/" # OPTIONAL - Folder path to fetch from
  # phaseAppEnvTag: "backend" # OPTIONAL - only sync secrets with this tag
  phaseHost: "https://console.phase.dev" # OPTIONAL - URL of the Phase Console instance
  pollingInterval: 60 # OPTIONAL - Minimum 5 seconds
  # redeployLabelSelector: "app=my-application" # OPTIONAL - narrow Deployment scans for auto-redeploy
  authentication:
    serviceToken:
      serviceTokenSecretReference:
        secretName: "phase-service-token" # Name of the service token with access to your Phase application
        secretNamespace: "default"
  managedSecretReferences:
    - secretName: "my-application-secret" # Name of the Kubernetes managed secret that Phase will sync
      secretNamespace: "default"
      secretType: Opaque
      # nameTransformer: lower-snake
      # template:
      #   metadata:
      #     labels:
      #       argocd.argoproj.io/secret-type: cluster
      #     annotations:
      #       example.com/owner: platform
```

Deploy the custom resource:

```fish
kubectl apply -f phase-secrets-operator-cr.yaml
```

Watch for `my-application-secret` managed secret being created:

```fish
watch kubectl get secrets
```

View the secrets:

```fish
kubectl get secret my-application-secret -o yaml
```

    The operator automatically synchronizes secrets every 60 seconds.

[Phase Kubernetes Operator - Docs](https://docs.phase.dev/integrations/platforms/kubernetes)


## Configuration Notes

### Namespaces

A `PhaseSecret` can only reference Secrets in its own namespace. This applies to the service token it reads and to the managed Secrets it writes. Any other `secretNamespace` is refused, and the refusal is reported as a `CrossNamespaceReferenceDenied` event on the `PhaseSecret`. The operator itself can run in any namespace.

To manage Secrets for several namespaces from one place, list the namespace your `PhaseSecret` resources live in:

```yaml
operator:
  env:
    PHASE_OPERATOR_ALLOW_CROSS_NAMESPACE_FROM: "platform" # separate several with spaces or commas, "*" for all
```

> [!WARNING]
> Anyone who can create or edit a `PhaseSecret` in a listed namespace can use and overwrite Secrets in every namespace. Only list namespaces that are restricted to cluster admins.

### Exact App Selection

Use `phaseAppId` when you want to avoid partial-name matching:

```yaml
spec:
  phaseAppId: "b6ad8824-7133-4839-8013-f87c2182fc61"
```

If both `phaseApp` and `phaseAppId` are set, `phaseAppId` takes precedence.

### Managed Secret Metadata

You can pass labels and annotations through to each managed Kubernetes Secret:

```yaml
metadata:
  namespace: argocd
spec:
  managedSecretReferences:
    - secretName: "argocd-cluster"
      secretNamespace: "argocd"
      secretType: Opaque
      template:
        metadata:
          labels:
            argocd.argoproj.io/secret-type: cluster
          annotations:
            example.com/owner: platform
```

For `kubernetes.io/service-account-token` Secrets, Kubernetes requires the service account annotation:

```yaml
spec:
  managedSecretReferences:
    - secretName: "phase-managed-sa-token"
      secretNamespace: "default"
      secretType: kubernetes.io/service-account-token
      template:
        metadata:
          annotations:
            kubernetes.io/service-account.name: "my-service-account"
```

### Auto-Redeploy

Deployments opt in by setting the annotation below on the Deployment metadata:

```yaml
metadata:
  annotations:
    secrets.phase.dev/redeploy: "true"
```

When a managed Secret changes, the operator patches matching Deployments with
`phase.autoredeploy.timestamp` on the pod template. Matching is based on
`containers[].envFrom[].secretRef.name`, preserving the legacy behavior.

Use `spec.redeployLabelSelector` to reduce Deployment list work in namespaces with many Deployments.

### Helm Values

The chart exposes operator runtime knobs through `operator.env`:

```yaml
operator:
  env:
    PHASE_VERIFY_SSL: "True"
    PHASE_DEBUG: "False"
    PHASE_OPERATOR_HTTP_RETRIES: "5"
    PHASE_OPERATOR_HTTP_BACKOFF: "1"
    PHASE_OPERATOR_MAX_CONCURRENT_RECONCILES: "4"
    PHASE_OPERATOR_ALLOW_CROSS_NAMESPACE_FROM: ""
```

### Upgrading from v2 to v3

v3 has one breaking change: a `PhaseSecret` can no longer reference Secrets in other namespaces by default (see [Namespaces](#namespaces)). List the `PhaseSecret` resources that do:

```fish
kubectl get phasesecrets.secrets.phase.dev -A --no-headers \
  -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,TOKEN:.spec.authentication.serviceToken.serviceTokenSecretReference.secretNamespace,SECRETS:.spec.managedSecretReferences[*].secretNamespace' |
awk '{ n = split($3 "," $4, ref, ","); for (i = 1; i <= n; i++) if (ref[i] !~ /^(<none>)?$/ && ref[i] != $1) { print; next } }'
```

If it prints nothing, upgrade without any changes. For each `PhaseSecret` it prints, do one of the following:

- **Use one namespace (recommended).** Put a service token Secret and a `PhaseSecret` in each namespace it writes to, and point `secretNamespace` to that namespace. If the old `PhaseSecret` was in another namespace, delete it. You can do this on v2, before you upgrade, and the synced Secrets stay in place throughout. Give each namespace a token that can only read the apps it needs, not a copy of a shared one.
- **Allow its namespace**, if only cluster admins can create `PhaseSecret` resources there. Leave it as it is, and pass `--set "operator.env.PHASE_OPERATOR_ALLOW_CROSS_NAMESPACE_FROM=<namespace>"` when you upgrade. Separate several with spaces.

Can't change everything first? Allow the namespaces for now, make the changes on v3, then upgrade once more with the setting empty (nothing after the `=`). Until then, those namespaces are as open as on v2.

Then upgrade the release:

```fish
helm repo update phase
helm upgrade phase-secrets-operator phase/phase-kubernetes-operator --reset-then-reuse-values --set image.tag=v3.0.0
```

- `--reset-then-reuse-values` keeps the values you set before, on this upgrade and on later ones. It needs Helm 3.14 or newer. On older versions, leave it out and pass all your values again, every time you upgrade.
- Don't skip `image.tag`. A `latest` or v2 tag carried over from your last release or a values file can leave the old operator running.

If you miss a `PhaseSecret`, its Secrets are not deleted. They stop receiving updates until you make one of the changes above. A minute after the upgrade, this should find nothing:

```fish
kubectl get events -A --field-selector involvedObject.kind=PhaseSecret,type=Warning
```

### Upgrading from v1 to v3

First list the `PhaseSecret` resources that use other namespaces, as described in [Upgrading from v2 to v3](#upgrading-from-v2-to-v3). If there are any, allow their namespaces when you upgrade, and make the changes on v3. Don't make them on v1, which can only run a limited number of `PhaseSecret` resources at a time.

Helm does not upgrade CRDs automatically. Apply the v3 CRD from the chart `crds/` directory before upgrading:

```fish
kubectl apply -f https://raw.githubusercontent.com/phasehq/kubernetes-secrets-operator/v3.0.0/phase-kubernetes-operator/crds/crd-template.yaml
```

Upgrade the release:

```fish
helm repo update phase
helm upgrade phase-secrets-operator phase/phase-kubernetes-operator --reset-then-reuse-values --set image.tag=v3.0.0
```

Existing managed Secrets are preserved and the Go operator performs one full resync on startup. Existing v1 `PhaseSecret` resources may still have the legacy Kopf finalizer; remove it once after upgrading so future deletes do not hang:

```fish
kubectl get phasesecrets.secrets.phase.dev -A \
  -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name --no-headers |
while read ns name; do
  kubectl patch phasesecret "$name" -n "$ns" --type=json \
    -p '[{"op":"remove","path":"/metadata/finalizers"}]'
done
```

### Design decisions

- Managed Secrets are updated in place. If Kubernetes rejects an update, the existing Secret is left untouched and the operator retries later; Secret availability is preferred over forced delete/recreate.
- Changing immutable Secret fields such as `type` may require manually deleting and recreating the Secret.
- `template.metadata` labels/annotations are merged into existing Secret metadata. Removing a key from the CR does not remove it from an existing Secret.
- `type: base64` expects a base64 value in Phase and preserves the workload-facing Kubernetes Secret payload.
- An unresolved `${...}` reference stops the sync by default, and existing Secrets are left untouched. Set `onSecretReferenceError: Warn` to sync it as-is.
- Auto-redeploy requires `secrets.phase.dev/redeploy`, an `envFrom.secretRef` match, and a changed managed Secret.
- The operator can write Secrets in every namespace, so a `PhaseSecret` is confined to its own namespace unless a cluster admin allows more. Auto-redeploy always scans Deployments in the `PhaseSecret` namespace only.

## Development:

1. Run the Go test suite

```
go test ./...
```

2. Create a local kind cluster (skip if you have one already setup)

```fish
kind create cluster
```

3. Export kindconfig

```
kind get kubeconfig --name "kind" > ~/.kube/config
```

Verify that the cluster is up:

```
kubectl get nodes
```

4. Create a copy of the CR (Custom Resource) and CRD (Custom Resource Definition):

```
cp cr-template.yaml dev-cr.yaml
```

```
cp crd-template.yaml dev-crd.yaml
```

Feel free to make changes

5. Create a secret in kubernetes containing the Phase Service Token

```fish
kubectl create secret generic phase-service-token \
 --from-literal=token=<YOUR_PHASE_SERVICE_TOKEN> \
 --type=Opaque \
 --namespace=default
```

6. Apply the CRD and CR respectively

```fish
kubectl apply -f dev-crd.yaml
```

```fish
kubectl apply -f dev-cr.yaml
```

7. Start the operator locally

```fish
go run ./cmd/manager
```

8. Build the operator container

```fish
docker build -t phase-kubernetes-operator-go:test .
```

9. Install the local chart into minikube

```fish
minikube image load phase-kubernetes-operator-go:test
helm upgrade --install phase-secrets-operator ./phase-kubernetes-operator \
  --namespace phase-operator \
  --create-namespace \
  --set image.repository=phase-kubernetes-operator-go \
  --set image.tag=test \
  --set image.pullPolicy=Never
```
