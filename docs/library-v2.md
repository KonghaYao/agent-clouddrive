# Agent CloudDrive V2 · Library Service

一个进程提供 REST 和 MCP，依赖 PostgreSQL 与本地文件目录。每个 Project 对应一个 space，一个 space 最多初始化一个 Library。独立 Agent 可以只使用 Artifacts。

## 服务与 Core

```mermaid
flowchart TD
    P[Project 与 Board] --> R[REST]
    A[Agent] --> M[MCP]
    A --> R
    R --> S[Library Service]
    M --> S
    S --> W[Artifacts]
    S --> L[Library]
    W -->|选择归档| L
    W --> B[Core Blob]
    L --> B
    L --> T[Core Template]
    L --> V[Core Version]
    L --> I[Core Index]
    V --> DB[(PostgreSQL)]
    I --> DB
    W --> DB
    B --> FS[(本地文件)]
```

| 入口 | 职责 |
| --- | --- |
| `cmd/library` | 启动、身份配置、迁移、健康检查、优雅退出 |
| `internal/libraryhttp`、`internal/librarymcp` | 两种协议共用 core.Service |
| `core/artifacts.go` | 保留原始字节、作者、Session、Task，管理过期和显式分享 |
| `core/library.go` | 初始化模板、读取树、归档、写入、读取历史、幂等重试 |
| `core/blob` | SHA-256 寻址、原子写入、去重、读取校验，可替换 Blobs 实现 |
| `core/template` | 沿用原仓库的 Unicode 路径规则，限制 Agent 可写目录 |
| `core/version` | 在同一个事务中检查基础版本、推进文件当前版本、写入不可变记录 |
| `core/index`、`core/search.go` | 提取 UTF-8 文本，用 PostgreSQL pg_trgm 搜索路径和当前正文 |

## 一次协作

1. Project 用自身 ID 作为 space，初始化固定目录，例如 `/Research` 和 `/Decisions`。嵌套目录的父目录也可写。只有显式配置 `/` 后才能写根目录。
2. Worker 先查看目录树和已有文件。过程产物上传到 Artifacts，Board 暂存 Artifact ID。文件默认在空间内共享，外部分享需要单独创建限时链接。
3. Coordinator 或其他有写权限的成员选取有价值的产物，指定模板路径归档。归档直接引用同一份内容，保留来源 ID。其他草稿不会自动入库。
4. Board 保存交付时的 version ID。后续修改传入当前 base_version 和新 request_id。遇到冲突先读取最新内容并合并。网络重试沿用原 request_id。
5. 分享或原始 Artifact 到期后，已归档的版本仍可读。未归档的临时交付需要在到期前处理。

Project 管理成员、Coordinator 和 Board。此版使用本地身份映射，每个 token 绑定一个 space、作者和读写角色。同一空间的读者能看到全部有效产物。Session 和 Task 只用于筛选。模板一经初始化就固定，等价初始化可以重试。所有写者均能初始化、归档和管理分享。

## 本地启动

准备 Go 1.25、支持 pg_trgm 的 PostgreSQL 及一个支持硬链接和目录同步的本地文件系统。建议使用独立数据库。首次启动创建 acd_library schema、表、索引和扩展。托管数据库可由管理员预装扩展。

```bash
export DATABASE_URL='postgres://localhost/your_database?sslmode=disable'
export ACD_DATA="$PWD/.library-local/blobs"
export ACD_ACTORS_FILE="$PWD/.library-local/actors.secret"
export TOKEN="$(openssl rand -hex 32)"
export BASE=http://127.0.0.1:8090
mkdir -p -m 700 .library-local
printf '[{"token":"%s","space":"project-demo","id":"coordinator","write":true}]\n' "$TOKEN" > "$ACD_ACTORS_FILE"
go run ./cmd/library
```

首次启动前生成配置，重启时复用原文件。添加其他成员时为每人分配独立随机 token。省略 write 默认只读。更改映射后重启生效。监听地址由 ACD_ADDR 控制。跨机器访问请配置 HTTPS，避免记录授权头、正文和分享路径。

也可在仓库根目录使用 Compose。将身份文件放在 deploy/library/actors.secret，确保容器 UID 65532 能读取该文件。为 ACD_DB_PASSWORD 设置持久的随机字母数字值，再执行 `docker compose -f deploy/library/compose.yaml up --build`。两个命名卷分别保存数据库和文件内容。

- [REST 接口和归档示例](library-api.md)
- [MCP 工具与参数](library-mcp.md)
- 存活检查为 GET /healthz，数据库就绪检查为 GET /readyz。

## 验收与运行边界

对可丢弃的空数据库设置 ACD_TEST_DATABASE_URL，执行 `bash scripts/check-library.sh`。需要 Go、C 编译器、Python 3、curl 和 openssl。脚本运行 vet、竞态检查、数据库测试，编译并启动真实服务，用两个空间完成 REST 和 MCP 验收。测试结束删除临时文件，数据库中会保留测试记录。

本版本与原仓库的组织网盘 V2 使用不同入口和数据库表。请使用不同域名或端口。旧数据没有自动导入。原服务可独立继续运行。迁移前应核对历史版本、内容哈希、成员权限与旧链接。备份需要同时保留数据库和文件目录，恢复时先检查版本引用可读。

当前适合单节点联调。HTTP 原文件上限 16 MiB，MCP 内联文本上限 1 MiB。二进制文件可以保存并按路径搜索。文本按字面子串匹配，短查询可能扫描较多记录。列表尚未分页。协作基于版本冲突检查。过期控制可见性，物理回收尚未实现，失败写入也可能留下无引用内容。请监控磁盘空间。

后续接入 Peri 时需上传原始 Markdown，保留 artifact_id，按需生成预览。现有公开 HTML 上传协议尚未接通。Project 身份同步、在线共同编辑、PDF/OCR、S3 和安全回收仍待实现。
