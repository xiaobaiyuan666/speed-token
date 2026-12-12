FROM golang:1.27-alpine AS build
WORKDIR /src
COPY main.go go.mod ./
RUN CGO_ENABLED=0 go build -o /devproxy .

FROM alpine:3.20
COPY --from=build /devproxy /devproxy
EXPOSE 3128 3129 1080 3130
ENTRYPOINT ["/devproxy"]
