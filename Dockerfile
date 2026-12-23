FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go ./
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o /hwmon .

# Has CA certificates and time zones, but no shell.
FROM gcr.io/distroless/static-debian12
COPY --from=build /hwmon /usr/local/bin/hwmon
ENTRYPOINT ["/usr/local/bin/hwmon"]
CMD ["master"]
