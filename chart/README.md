# solarbank-bot Helm Chart

Deploys `solarbank-bot` as a single-replica (`Recreate` strategy, `readOnlyRootFilesystem: true`, distroless non-root UID 65532) Kubernetes Deployment with `/healthz` and `/readyz` HTTP probes.

## Quickstart

```bash
helm template solarbank-bot ./chart \
  --set solix.existingSecret=solarbank-bot \
  --set mqtt.host=mosquitto.default.svc.cluster.local
```

The referenced Kubernetes Secret must contain `SOLIX_EMAIL` and `SOLIX_PASSWORD`.

Set `replicaCount: 0` while the legacy Home Assistant `anker_solix` integration is still active on the same Anker Cloud account to avoid session kickouts during pre-cutover rollout.
