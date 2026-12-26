FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
COPY static ./static
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /server . && mkdir /data

FROM scratch
COPY --from=build /server /server
# Новий том Docker успадковує власника цієї теки.
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
VOLUME /data
EXPOSE 8787
ENTRYPOINT ["/server", "-data", "/data"]
