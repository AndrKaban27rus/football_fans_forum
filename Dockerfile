FROM golang:1.27-bookworm AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

FROM source AS test
CMD ["go", "test", "-race", "-v", "./..."]

FROM source AS build
RUN CGO_ENABLED=0 go build -trimpath -o /forum .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /forum /usr/local/bin/forum
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["forum"]
