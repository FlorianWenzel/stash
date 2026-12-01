FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The tests that need a Postgres skip themselves here; CI runs them.
RUN CGO_ENABLED=0 go test ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /stash . \
 && mkdir /data

# Nothing but the program: no shell, no package manager, no libraries. The
# web pages and the time zones are inside it. /data is where the photos go;
# mount something lasting there.
FROM scratch
# The certificate authorities, for calling the vision model over HTTPS.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /stash /stash
COPY --from=build --chown=1000:1000 /data /data
USER 1000:1000
ENV PORT=8080 STASH_DATA_DIR=/data
EXPOSE 8080
VOLUME /data
ENTRYPOINT ["/stash"]
