FROM --platform=$BUILDPLATFORM node AS frontend

ARG KOITO_VERSION
ENV VITE_KOITO_VERSION=$KOITO_VERSION
ENV BUILD_TARGET=container

WORKDIR /client
RUN npm install -g corepack
RUN corepack enable && corepack prepare yarn@4 --activate
COPY ./client/package.json ./client/yarn.lock ./client/.yarnrc.yml* ./
RUN yarn install --immutable
COPY ./client .

RUN yarn run build

RUN find ./build/client -type f \( -name "*.js" -o -name "*.css" -o -name "*.html" -o -name "*.svg" \) -exec gzip -k -9 {} \;

FROM golang:1.26-alpine3.24 AS backend

ARG KOITO_VERSION
ENV CGO_ENABLED=1
ENV GOOS=linux

WORKDIR /app

RUN apk add --no-cache gcc musl-dev pkgconf vips-dev

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN go build -ldflags "-s -w -X main.Version=$KOITO_VERSION" -o app ./cmd/api


FROM alpine:3.24 AS final

WORKDIR /app

RUN apk add --no-cache vips ca-certificates

COPY --from=backend /app/app ./app
COPY --from=frontend /client/build/client ./client/build/client

EXPOSE 4110

ENTRYPOINT ["./app"]
