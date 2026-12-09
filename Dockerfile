FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/capi-dashboard .

# kubectl for the shell of the console (a static binary, checked against its published checksum).
FROM golang:1.27 AS kubectl
ARG KUBECTL_VERSION=v1.35.12
ARG TARGETARCH
RUN url=https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH:-amd64}/kubectl \
 && curl -fsSLo /kubectl "$url" \
 && echo "$(curl -fsSL "$url.sha256")  /kubectl" | sha256sum -c - \
 && chmod 0755 /kubectl

# Minimal image: a single static binary with the web UI embedded, and kubectl.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/capi-dashboard /capi-dashboard
COPY --from=kubectl /kubectl /usr/local/bin/kubectl
ENV HOST=0.0.0.0 PORT=8080 KUBECTL=/usr/local/bin/kubectl
EXPOSE 8080
USER 65532:65532
ENTRYPOINT ["/capi-dashboard"]
