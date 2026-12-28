FROM golang:1.27-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY fetch-go2rtc.sh ./
RUN ./fetch-go2rtc.sh
COPY . .
# The cache mount keeps rebuilds short: tsnet is a large dependency.
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /judasz . && mkdir /state

# Static binary, CA certificates and time zones. No shell, runs as nonroot.
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /judasz /judasz
COPY --from=build --chown=nonroot:nonroot /state /state
ENV STATE_DIRECTORY=/state
VOLUME /state
ENTRYPOINT ["/judasz"]
