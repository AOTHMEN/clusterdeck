FROM --platform=$BUILDPLATFORM golang:1.27@sha256:a9a48511c94092783cd3f8021dc1588e1a8c38c7a1a1365dc14014785c9da7bc AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/capi-dashboard .

# kubectl for the shell of the console. Upstream binaries are built with an older Go
# and older golang.org/x modules, so kubectl is rebuilt from the same upstream source
# with the current toolchain and patched dependencies (see build/kubectl/go.mod).
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:a9a48511c94092783cd3f8021dc1588e1a8c38c7a1a1365dc14014785c9da7bc AS kubectl
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY build/kubectl/go.mod build/kubectl/go.sum ./
RUN go mod download
COPY build/kubectl/main.go ./
RUN v=k8s.io/component-base/version cv=k8s.io/client-go/pkg/version \
 && KUBECTL_VERSION=$(go list -m -f '{{.Version}}' k8s.io/kubectl | sed 's/^v0\./v1./') \
 && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /kubectl -ldflags="-s -w \
    -X $v.gitVersion=${KUBECTL_VERSION} -X $v.gitTreeState=clean \
    -X $cv.gitVersion=${KUBECTL_VERSION} -X $cv.gitTreeState=clean" .

# Minimal image: a single static binary with the web UI embedded, and kubectl.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/capi-dashboard /capi-dashboard
COPY --from=kubectl /kubectl /usr/local/bin/kubectl
ENV HOST=0.0.0.0 PORT=8080 KUBECTL=/usr/local/bin/kubectl
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/capi-dashboard"]
