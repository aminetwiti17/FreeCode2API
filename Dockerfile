# 构建：纯静态 Go 二进制，运行镜像用 alpine。
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION:-dev}" -o /out/freecode2api .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/freecode2api /usr/local/bin/freecode2api
WORKDIR /data
# 状态文件放在 /data（挂卷即可持久化账号与密钥）。
ENV FREECODE2API_HOST=0.0.0.0 \
    FREECODE2API_PORT=10088 \
    FREECODE2API_DATA_PATH=/data/freecode2api-data.json
EXPOSE 10088
ENTRYPOINT ["/usr/local/bin/freecode2api"]
