# The Go twin of actuarial.tasks:simulate. Build from the repo root, so the Go SDK is in context:
#   docker build -f apps/actuarial/simulate-go/Dockerfile -t dce-actuarial-go:dev .
FROM golang:1.26 AS build
WORKDIR /src
COPY sdk/go sdk/go
COPY apps/actuarial/simulate-go apps/actuarial/simulate-go
WORKDIR /src/apps/actuarial/simulate-go
RUN go mod download && CGO_ENABLED=0 go build -trimpath -ldflags=-s -o /simulate .

FROM gcr.io/distroless/static-debian12
COPY --from=build /simulate /simulate
ENTRYPOINT ["/simulate"]
