FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
RUN CGO_ENABLED=0 go build -o /mockupstream .

FROM alpine:3.20
COPY --from=build /mockupstream /mockupstream
EXPOSE 9100
ENTRYPOINT ["/mockupstream", "-addr", ":9100"]
