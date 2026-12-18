FROM --platform=$BUILDPLATFORM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /integrationsd ./cmd/integrationsd

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/getsphericon/integrations"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /integrationsd /integrationsd
USER 65532:65532
EXPOSE 8443
ENTRYPOINT ["/integrationsd"]
