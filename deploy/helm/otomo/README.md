# otomo Helm chart (preview)

A preview: whether Kubernetes is a supported way to run otomo 1.0 is not decided. The guide is
`docs/guide/helm-preview.md`; every value is described in `values.yaml`.

The chart follows `deploy/compose.yaml`: same images (`<registry>/otomo-<name>`, or digests from a
release's `images.lock` under `global.images`), same environment per service, Compose profiles as
`profiles.*` switches. When you change a service's environment in `compose.yaml`, change its entry
in `values.yaml` too.

Check it:

```sh
helm lint deploy/helm/otomo
helm template otomo deploy/helm/otomo -n otomo | kubeconform -strict -ignore-missing-schemas -summary
```
