# Headless teardown image: a static `dev` and a pinned kubectl, run as a
# non-root user with no shell. See docs/architecture.md "Headless teardown".
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w' -o /out/dev ./cmd/dev

FROM registry.k8s.io/kubectl:v1.36.7@sha256:3f2cf571aa96e47b5df0c4770aef92322e9c6542ca8c3c412a5cb6c108a24ecc AS kubectl

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=kubectl /bin/kubectl /usr/local/bin/kubectl
COPY --from=build /out/dev /usr/local/bin/dev
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/dev"]
