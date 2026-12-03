// Package deploypolicy holds checks that keep the production manifests in
// deploy/ consistent with the container images this repository builds.
//
// The kubelet refuses a container whose pod sets runAsNonRoot when the image
// config still runs as root, so a manifest and its Containerfile have to agree
// on the user. Those checks live in tests so `go test ./...` fails instead of
// the cluster.
package deploypolicy
