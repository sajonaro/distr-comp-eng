# The DCE driver: one static Go binary. Task images are separate (apps/).
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /dce-driver ./cmd/dce-driver

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /dce-driver /dce-driver
ENTRYPOINT ["/dce-driver"]
