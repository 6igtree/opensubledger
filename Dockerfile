FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY spec ./spec
COPY internal ./internal
COPY cmd ./cmd
RUN CGO_ENABLED=0 go build -trimpath -o /out/logistics ./cmd/logistics && \
    CGO_ENABLED=0 go build -trimpath -o /out/opensubledger ./cmd/opensubledger && \
    CGO_ENABLED=0 go build -trimpath -o /out/worker ./cmd/worker && \
    CGO_ENABLED=0 go build -trimpath -o /out/demo ./cmd/demo

FROM build AS fault-build
RUN CGO_ENABLED=0 go test -trimpath -p 2 -vet=off -c -o /fault-worker ./cmd/worker

FROM scratch AS fault-worker
COPY --from=fault-build /fault-worker /fault-worker
USER 65532:65532
ENTRYPOINT ["/fault-worker"]

FROM scratch
COPY --from=build /out/ /
WORKDIR /app
COPY examples ./examples
USER 65532:65532
ENTRYPOINT ["/logistics"]
CMD ["init"]
