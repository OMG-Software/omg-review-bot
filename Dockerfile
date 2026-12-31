# A small image of the bot: see "Docker and Unraid" in the README.
# Keep the Go version in step with go.mod: an older one than it asks for fails the build.
FROM golang:1.27-alpine AS build
# Go runs git to record the commit that -version shows.
RUN apk add --no-cache git
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /prbot ./cmd/prbot

FROM alpine:3
# git is for the local clones that the model's tools read.
RUN apk add --no-cache ca-certificates git tzdata \
 && install -d -o 99 -g 100 -m 0700 /data
COPY --from=build /prbot /usr/local/bin/prbot
ENV PRBOT_LISTEN=0.0.0.0:8080 PRBOT_DATA=/data
EXPOSE 8080
# nobody:users on Unraid
USER 99:100
ENTRYPOINT ["prbot"]
