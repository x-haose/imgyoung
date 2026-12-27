# 前端阶段:在构建机原生架构上构建管理后台产物,交给下方 go:embed
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/web
RUN corepack enable pnpm
COPY web/package.json web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY web/ ./
# 前端构建先从接口文档生成类型,文档在上一级的 api/
COPY api/openapi.yaml /src/api/openapi.yaml
RUN pnpm build

# 构建阶段:在构建机原生架构上纯 Go 静态交叉编译(内嵌前端产物),并预创建数据目录(属主 nonroot)
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
# 构建上下文不含 .git,版本与提交由 --build-arg 传入;TARGETOS/TARGETARCH 由 BuildKit 按目标平台注入
ARG VERSION=devel
ARG COMMIT=
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -tags nodynamic \
    -ldflags="-s -w -X github.com/x-haose/imgyoung/internal/infra/version.Version=${VERSION} \
    -X github.com/x-haose/imgyoung/internal/infra/version.Commit=${COMMIT} \
    -X github.com/x-haose/imgyoung/internal/infra/version.Date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
    -o /out/imgyoung ./cmd/imgyoung \
    && mkdir -p /out/data && chown 65532:65532 /out/data

# 运行阶段:distroless 静态基底(无 shell、无包管理器,最小攻击面),nonroot 运行
FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/imgyoung /imgyoung
COPY LICENSE web/licenses/ /licenses/
# /data 必须在镜像内先以 nonroot 属主存在,否则匿名卷挂载后 uid 65532 无写权限
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV IMGYOUNG_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8721
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 CMD ["/imgyoung", "-healthcheck"]
ENTRYPOINT ["/imgyoung"]
