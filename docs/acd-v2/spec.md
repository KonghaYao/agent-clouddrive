# ACD V2 冻结约定（M0）

本文件是 V2 实现与验收的接口锚点。原型文档与 `ACD-V2-PLAN.md` 冲突时以计划为准。

## 边界

- 服务只认识 Space、Folder、File、Version、Blob、Share、Metadata、Grant、Request。
- 活动路由、表、MCP 工具、配置和必需字段中不出现 Artifact、Library、Project、Board、Session、Task、Agent 等产品概念。
- 旧 `cmd/api|worker|maintenance` 网盘保持独立，不修改。原型 `cmd/library`、`internal/libraryhttp|librarymcp` 在 V2 完成后移除。
- 只部署一个 `cmd/acd`。REST `/v2` 与 MCP `/mcp` 共用 `core.Store`。

## 错误码

| code | HTTP | 含义 |
|---|---|---|
| `invalid_input` | 400 | 参数、路径、游标、metadata、大小或状态组合非法 |
| `unauthorized` | 401 | 缺失或无效凭据 |
| `forbidden` | 403 | 身份已知但权限不足，或固定目录策略禁止 |
| `not_found` | 404 | 对象不存在、跨空间、已过期或已删除 |
| `version_conflict` | 409 | `base_version` / `revision` 不匹配 |
| `request_conflict` | 409 | 相同 `request_id` 携带不同指纹或操作 |
| `path_conflict` | 409 | 名称占用、非空目录删除、循环移动 |
| `too_large` | 413 | 超过上传或内联限制 |
| `temporary_failure` | 503 | 依赖暂不可用 |
| `internal_error` | 500 | 未分类失败，不泄露内部数据 |

MCP 工具失败时 `isError=true`，`content[0].text` 为 `{"code":"...","message":"..."}`；成功时使用 `structuredContent`。

## 数据库不变量

- `acd.spaces(id, name, mode, explicit_folders, created_at)`，mode 为 `free|fixed`。
- `acd.entries` 统一保存目录与文件名称空间：`(space_id,parent_id,name)` 唯一，`(space_id,path)` 唯一且可延迟；根目录 `parent_id=NULL,path='/'`。
- `acd.files`：`entry_id` 主键，`head_version_id` 通过可延迟复合外键保证属于同一文件；`expires_at`、`deleted_at`、`revision`、`metadata`。
- `acd.versions` 只追加：`seq` 同文件唯一且递增，指向不可变 SHA-256 blob；历史不含可变路径。
- `acd.space_folders`：固定空间策略。显式目录加补全父目录可写；根目录仅在显式声明时开放。
- `acd.grants(actor_id,space_id,role)`：reader < writer < owner。静态配置只负责身份与 `create_space`。grant 仅由该 space 的 owner 通过 REST/MCP 管理（CLI 为管理入口），且最后一个 owner 不可被降级或移除。
- `acd.requests(actor_id,request_id,fingerprint,operation,space_id,result)`：唯一键与写事务共同保证幂等。
- `acd.blobs(hash,size,reclaim_state)`；GC 与写入共用 `pg_advisory_xact_lock` 按内容串行。
- `acd.shares`：绑定固定 `version_id`，只存 `token_hash`；撤销/过期/文件失效后持续无效。
- `acd.search_docs` 是可重建的当前版本派生索引，只用于搜索。

## 路径

绝对路径、UTF-8、NFC、大小写敏感；组件 ≤255 字节、路径 ≤1800 字节。拒绝空段、`.`/`..`、反斜杠、控制字符、百分号编码的分隔符或点段、根目录写文件（除固定空间显式允许根）。移动子树时更新所有后代路径，循环、覆盖、跨空间隐式移动均拒绝。移动文件或目录时同时把被移动条目的 `parent_id` 更新为目标父目录；后代条目的 `parent_id` 保持不变。

目录只有在“可见子项”为空时才能删除：存在任何子目录或存活文件时返回 409 `path_conflict`。仅包含已软删或已过期文件时允许删除，并在同一事务中清理这些不可见文件子项（依次删除 share、version、file、entry；`search_docs` 随 file 级联清理）。不可见文件随目录删除一并清理，删除后不可恢复；同一路径随后可重新创建。

## 写入

`request_id` 必填。目标二选一：`path`（create-only）或 `file_id + base_version`（update）。来源二选一：`data_base64`/MCP `text`（零字节合法）或 `source_version{space_id,version_id}`（固定版本复制，复用 blob）。跨空间复制要求调用者同时持有源 reader 与目标 writer，并在提交事务内复核。新文件默认永久、私有、无 metadata 继承。

提交在短事务内完成：按请求键串行、复核授权与生命周期、锁定文件行、分配 seq、插入版本、推进 head、更新索引与请求结果。响应丢失后可安全重放；源过期后重放仍返回原结果，但不检查源权限。

## 生命周期与分享

过期或软删后列表、搜索、历史、复制、下载、分享立即拒绝。分享只读固定版本；令牌只返回一次；撤销按 share_id；文件删除或恢复时撤销旧分享。目录删除时，其下已软删或已过期的不可见文件连同历史版本与分享一并清理，不可恢复。GC 默认 7 天宽限期、默认 dry-run；只有无版本引用的 blob 可物理删除。

## 协议

REST 统一前缀 `/v2`，空间作用域 `/v2/spaces/{space_id}`；MCP Streamable HTTP 为 `/mcp`。健康检查 `/healthz`、`/readyz`。OpenAPI 与 MCP 输入输出样例见同目录。
