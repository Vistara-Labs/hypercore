FROM golang:1.23.12-bookworm@sha256:167053a2bb901972bf2c1611f8f52c44d5fe7e762e5cab213708d82c421614db AS builder
WORKDIR /app

RUN apt update && apt install -y make git

RUN CGO_ENABLED=0 go install -trimpath github.com/awslabs/tc-redirect-tap/cmd/tc-redirect-tap@34bf829e9a5c99df47318c7feeb637576df239fc

COPY go.mod go.sum ./
RUN go mod download -x

COPY . .

ARG HYPERCORE_VERSION=dev
RUN make build VERSION="$HYPERCORE_VERSION"
