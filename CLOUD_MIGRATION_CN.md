# CLIProxyAPI 云端迁移与发布

> **禁止使用 iCloud 更新镜像。** 首次迁移、日常更新和回滚都在云端完成。停用指向本项目的旧发布任务，不通过同级 `image-loader` 的 iCloud 脚本、同步目录、分享链接或历史镜像包交付版本。

以下示例适用于单台 Linux 云主机，默认采用独立实例和文件存储。云主机从自有 Git 仓库获取源码并构建镜像。运行文件放在 `~/services/CLIProxyAPI/run/`，与源码分离。需要 Bash、Git、Docker、Buildx、Compose、curl 和 jq。执行前确认主机和 `docker context show`，遇错停止。

| 要做的事 | 执行范围 |
| --- | --- |
| 云端接手代码和构建 | 第 1、2 节。云端已检出正确提交时直接从第 2 节开始，按实际路径调整 `src/` 和相邻的 `run/`。 |
| 搬迁运行中的服务 | 依次完成第 1 至 5 节，先按第 3 节确认存储模式。 |
| 日常发版或回退 | 第 6 节。保留配置、认证目录和插件。 |

与 new-api 一起迁移时，先准备两个镜像。停机顺序为 new-api → CLIProxyAPI，启动顺序为 CLIProxyAPI → new-api。两者共用 `ai-gateway` 网络，仅网关提供公网 HTTPS 入口。

## 1. 迁移定制分支

2026-12-14 核对时，发布分支是 **`master`（`5bd738249`）**。本地 `main` 跟踪上游 `origin/main`（`4481f7901`），`master` 多出 9 个提交，包含 Codex WebSocket 大请求处理、Gemini 流式处理和 Docker 编译缓存调整。不要用上游 `main` 或 `eceasy/cli-proxy-api:latest` 覆盖定制版。

在原机的 `CLIProxyAPI` 根目录审查工作区和历史，先将要带走的改动及本文提交到 `master`。核对 `git remote get-url origin`，当前它指向上游。把 `CPA_GIT` 设为自有仓库的 SSH 地址，确认自动发布任务不会推向上游镜像库。若目标仓库已有对应提交，跳过最后的推送命令。

```bash
set -eu
git status --short --branch -uall
git log -1 --oneline master
git rev-list --left-right --count origin/main...master
test "$(git branch --show-current)" = master
test -z "$(git status --porcelain)"
git rev-parse HEAD
git push "${CPA_GIT:?请指定自有仓库}" refs/heads/master:refs/heads/master
```

在云主机设置相同的 `CPA_GIT`，把 `CPA_SHA` 设为上面输出的完整提交号。以下初始化只做一次。云端示例把自有仓库命名为 `cloud`，把上游命名为 `origin`。已有检出按远程地址对应替换名称。

```bash
set -eu
umask 077
mkdir -p ~/services/CLIProxyAPI/run/{auths,logs,plugins}
cd ~/services/CLIProxyAPI
git clone --origin cloud --branch master "${CPA_GIT:?}" src
cd src
test "$(git rev-parse HEAD)" = "${CPA_SHA:?请指定交接提交号}"
git remote add origin https://github.com/router-for-me/CLIProxyAPI.git
docker network inspect ai-gateway >/dev/null 2>&1 || docker network create ai-gateway
```

## 2. 在云主机构建

[Dockerfile](./Dockerfile) 使用 CGO 构建 Linux 服务，按目标机架构执行。使用专用的干净检出目录。`.gitignore` 和 `.dockerignore` 的范围不同，尤其不要把真实 `.env`、插件、凭据和存储缓存留在构建目录中。

```bash
set -eu
cd ~/services/CLIProxyAPI/src
test "$(git branch --show-current)" = master
test -z "$(git status --porcelain --ignored)"
sha=$(git rev-parse HEAD)
test "$sha" = "${CPA_SHA:?请指定本次发布提交号}"
platform=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')
tag="${sha}-$(date -u +%Y%m%d%H%M%S)"
docker buildx build --platform "$platform" --load \
  --build-arg VERSION="$(git describe --tags --always)" \
  --build-arg COMMIT="$sha" \
  --build-arg BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  -t "cli-proxy-api:$tag" .
docker image inspect "cli-proxy-api:$tag" --format '{{.Id}} {{.Os}}/{{.Architecture}}'
printf 'CLI_PROXY_IMAGE=cli-proxy-api:%s\n' "$tag" > ../run/next.env
```

记录镜像 ID 和标签。若使用独立云端构建机，指定运行机架构，将 `--load` 换成 `--push`，标签添加私有仓库前缀，跳过后两行本地镜像操作。运行机用 `docker pull 仓库路径@sha256:摘要` 拉取同一镜像，将 `run/next.env` 写为 `CLI_PROXY_IMAGE=仓库路径@sha256:摘要`，再用 `docker image inspect` 记录本地镜像 ID。

## 3. 确认配置和凭据存在哪里

检查旧实例的启动参数、环境变量名、配置和实际挂载。`config.yaml`、`auths/`、`plugins/` 和 `.env` 通常未纳入 Git，必须单独交接。通过加密通道传输，限制文件权限，不在日志、仓库或工单中记录密钥。旧容器若使用默认名称，可用以下命令只查看镜像和卷映射。

```bash
docker inspect --format '{{.Config.Image}} {{.Image}}{{range .Mounts}}{{println}}{{.Source}} -> {{.Destination}}{{end}}' cli-proxy-api
```

| 原运行模式 | 迁移操作 |
| --- | --- |
| 文件存储 | 表下方的目录映射适用于此模式。停写后迁入实际配置和完整认证目录，不能只复制几个账号 JSON 文件。 |
| PostgreSQL、对象存储或 Git 存储 | 按 [.env.example](./.env.example) 保留原来的 `PGSTORE_*`、`OBJECTSTORE_*` 或 `GITSTORE_*`，核对库和 schema、桶、仓库分支及访问权限。备份远端数据，将相应本地缓存路径挂到持久卷。不要意外启用第二套后端。 |
| CLIProxyAPIHome | 走 [集群模板](./docker-compose.cluster.yml) 和 [.env.cluster.example](./.env.cluster.example)。核对 `HOME_JWT`、`CLI_PROXY_HOME_PATH`、证书和控制面连接，保留原节点身份，避免新旧节点同时使用它。指定定制镜像、收紧端口和拉取策略，跳过下文的独立实例配置。Home 模式关闭本地管理 API。 |

使用远程存储时，在第 4 节的 `cli-proxy-api` 服务下添加 `env_file: [./store.env]`，将需要的变量存入权限为 `600` 的 `run/store.env`，按实际路径补挂载。若后端负责提供配置及认证文件，去掉不适用的本地挂载和第 5 节对应的文件检查。若启用 `OBJECTSTORE_ALLOW_UNCONDITIONAL=true`，必须持久化 `OBJECTSTORE_LOCAL_PATH` 并保证只有一个写入实例。

`run/.env` 只存镜像引用。Compose 用于插值的 `.env` 不会自动把所有变量传进容器，原部署的环境文件应另行核对，避免被发布命令覆盖。

### 文件模式交接清单

| 云主机 `run/` 下的文件 | 容器路径 | 核对内容 |
| --- | --- | --- |
| `config.yaml` | `/CLIProxyAPI/config.yaml` | [配置模板](./config.example.yaml) 仅用于对照。保留实际 `server.server-id`、上游配置、模型别名、路由规则和访问密钥。 |
| `auths/` | `/root/.cli-proxy-api` | 对应 `oauth.auth-dir`。一并保留默认的 `kv.db`，若改过 `server.kv-store.path`，额外挂载实际文件所在目录。 |
| `plugins/` | `/CLIProxyAPI/plugins` | 核对 `plugins.dir` 和已启用插件。动态库需匹配 Linux 和目标 CPU 架构。 |
| `logs/` | `/CLIProxyAPI/logs` | 按需要迁移旧日志，限制读取权限并保留轮转设置。 |

1. 先核对 `server.host`、`server.port`、`server.tls`。下文假设容器内 `host: ""`、端口 `8317`、内网 HTTP。替换旧机器专有的路径、代理和仅在本地可达的上游地址。
2. `access.api-keys` 应保留授权客户端使用的密钥，移除全部 `your-api-key-*` 示例项，否则可能进入安全模式并停用代理接口。上游 OAuth 凭据、客户端密钥、管理密钥各自独立。
3. 默认保持 `management.allow-remote: false`，未使用管理功能时留空 `management.secret-key`，不注入 `MANAGEMENT_PASSWORD`。后者会允许远程管理。需要管理时只走受控入口，使用 [v8 管理 API](./docs/management-api-v8.md)，禁止向公网转发管理路由和 `/management.html`。
4. 不必因运行在云端就设置 `DEPLOY=cloud`。该模式下配置缺失或无效时进程可能处于等待状态，容器运行并不能证明服务就绪。

## 4. 配置独立实例

将以下内容保存为 `~/services/CLIProxyAPI/run/compose.yaml`。仓库的 [默认 Compose](./docker-compose.yml) 会尝试拉取镜像并映射多个 OAuth 回调端口。[docker-build.sh](./docker-build.sh) 还会启动服务。云端使用下方独立配置，回调端口按需临时绑定宿主机回环地址并通过受控隧道访问。

```yaml
name: cloud-cliproxyapi
services:
  cli-proxy-api:
    image: ${CLI_PROXY_IMAGE:?请指定云端构建的镜像}
    pull_policy: never
    restart: unless-stopped
    stop_grace_period: 90s
    environment:
      TZ: Asia/Shanghai
    ports:
      - "127.0.0.1:8317:8317"
    volumes:
      - type: bind
        source: ./config.yaml
        target: /CLIProxyAPI/config.yaml
        bind:
          create_host_path: false
      - ./auths:/root/.cli-proxy-api
      - ./logs:/CLIProxyAPI/logs
      - ./plugins:/CLIProxyAPI/plugins
networks:
  default:
    external: true
    name: ai-gateway
```

## 5. 停写、启动与验收

先暂停调用方，等待流式请求完成并关闭长连接，再停止旧代理，避免两台机器同时刷新同一组 OAuth 凭据。保存旧镜像、配置、认证目录、插件以及外部存储快照。同步最后一次变更并校验文件。确保运行用户可写配置、认证和日志目录。

### 首次迁移文件

以下命令适用于旧机的 `config.yaml`、`auths/` 和 `plugins/` 在同一目录的情况。两端装好 rsync，在旧机将 `OLD_CPA` 设为这个目录，`CLOUD_HOST` 设为已核对的 SSH 目标（如 `deploy@cloud.example.com`）。自定义挂载应按第 3 节逐项对应，未使用插件时省略 `plugins`。

```bash
set -eu
cd "${OLD_CPA:?请指定旧机运行目录}"
rsync -a --checksum --dry-run --itemize-changes -e ssh \
  config.yaml auths plugins "${CLOUD_HOST:?}:services/CLIProxyAPI/run/"
```

先预览，确认目标为未启用的云端目录后去掉 `--dry-run` 执行。再次预览应无文件内容差异。不要把旧机的整个工作区、`.env` 或不兼容的插件直接覆盖到云端。

### 启动及后续更新

```bash
set -eu
cd ~/services/CLIProxyAPI/run
unset CLI_PROXY_IMAGE
test -f config.yaml
test -s config.yaml
test -s next.env
chmod 600 config.yaml
chmod 700 auths logs plugins
docker compose --env-file next.env config -q
docker image inspect "$(docker compose --env-file next.env config --images)" --format '{{.Id}}'
if test -s .env && ! cmp -s .env next.env; then cp .env previous.env; fi
cp next.env .env
docker compose up -d --no-build --pull never cli-proxy-api
docker compose ps
docker inspect --format '{{.Image}}' "$(docker compose ps -q cli-proxy-api)"
```

等待启动完成，核对镜像 ID 与第 2 节一致。如有异常，在 `run/` 查看 `docker compose logs --tail 100 cli-proxy-api`，分享前脱敏。以下检查适用于已启用客户端密钥的文件模式，使用实际拥有模型权限的测试密钥。

```bash
set -euo pipefail
base=http://127.0.0.1:8317
curl -fsS "$base/healthz" | jq -e '.status == "ok"'
test "$(curl -sS -o /dev/null -w '%{http_code}' "$base/v1/models")" = 401
read -rs -p '输入 CLIProxyAPI 客户端密钥 ' key
printf 'Authorization: Bearer %s\n' "$key" | curl -fsS -H @- "$base/v1/models" | jq -e '.data | length > 0'
unset key
```

- `/healthz` 只检查进程。模型为空时核对认证目录、上游账号、模型别名和示例密钥。使用授权的测试账号验证一次实际流式请求。使用 Codex 时还需验证 `/v1/responses` 的 WebSocket 连接和大请求传输。
- 联用 new-api 时，将其 OpenAI 兼容渠道的基础地址设为 `http://cli-proxy-api:8317`，不追加 `/v1`，渠道密钥使用 `access.api-keys` 中分配给网关的值。切勿填写管理密钥或上游 OAuth 令牌。
- 启动 new-api 并从其容器访问 `http://cli-proxy-api:8317/healthz`。通过网关完成一次端到端验证后再恢复入口。检查公网无法直接访问 `8317` 和回调端口，观察认证刷新、上游错误和长连接状态。

## 6. 日常更新与回滚

**更新**时在 `src/` 执行 `git fetch cloud master` 和 `git merge --ff-only cloud/master`，核对 `git rev-parse HEAD`，将 `CPA_SHA` 更新为批准的提交。同步上游时先执行 `git fetch origin main`，审查 `origin/main` 的差异，合并、回归后再发布定制 `master`。重复第 2、5 节，跳过首次文件迁移。保留 `run/` 中的持久化文件及上一镜像。

若云主机沿用仓库的 [原始 Compose](./docker-compose.yml)，保留其项目名、挂载和其他环境变量。先保存原镜像引用，只更新部署环境中的 `CLI_PROXY_IMAGE`，再在原目录执行 `docker compose up -d --no-deps --no-build --pull never cli-proxy-api`。每次重建都要显式传入 `--pull never` 覆盖原来的 `pull_policy: always`。回退时换回原引用并重建。不要同时启动第 4 节的第二套服务。

**回滚**前暂停调用方，保存最新配置与凭据。确认上个版本能读取现有配置、插件和认证数据后，在 `run/` 执行以下命令并重做验收。失败版本尚未验收时不要重复覆盖 `previous.env`。

```bash
set -eu
cd ~/services/CLIProxyAPI/run
unset CLI_PROXY_IMAGE
test -s previous.env
docker compose --env-file previous.env config -q
docker image inspect "$(docker compose --env-file previous.env config --images)" --format '{{.Id}}'
cp previous.env .env
docker compose up -d --no-build --pull never cli-proxy-api
```

首次迁移没有 `previous.env` 时，停掉新实例，核对迁入后是否刷新过令牌或改写过配置，再用匹配的状态恢复旧实例和入口。若已发生凭据轮换，不能直接用旧备份覆盖新凭据。若旧版本无法读取更新后的 v8 配置，在隔离目录恢复对应的配置副本验证。不要删除认证目录或执行 `docker compose down -v`。
