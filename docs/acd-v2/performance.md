# 单节点资源基线（2026-12-04）

这是一次开发机上的单进程基线，不是生产 SLO，也不作为通过门槛。脚本使用固定随机种子，
所有指标包含 HTTP、认证、PostgreSQL、搜索索引和本地 blob 目录的开销。

## 环境与数据

| 项 | 值 |
|---|---|
| 主机 | macOS 26.5.1，arm64，10 逻辑 CPU |
| Go | 1.25.0（构建） |
| PostgreSQL | 17.12，本机，单库 |
| 服务 | 单个 `cmd/acd` 进程，REST `/v2` + MCP `/mcp` |
| 文件数 | 10,000（中文/英文名与正文混合） |
| 历史更新 | 1,000（10%） |
| 搜索 | 6 个查询 × 20 次；查询为 `中文`、`english`、`keyword`、`文档`、`alpha`、`中` |
| 随机种子 | 42 |

## 结果

| 阶段 | 并发 | 次数 | p50 | p95 | p99 | 吞吐 | 错误 |
|---|---:|---:|---:|---:|---:|---:|---:|
| 首次写入 | 4 | 10,000 | 33.22 ms | 45.95 ms | 51.21 ms | 119.51/s | 0 |
| 历史更新 | 16 | 1,000 | 83.88 ms | 114.93 ms | 133.76 ms | 187.65/s | 0 |

| 查询 | p50 | p95 | p99 | 平均命中（limit=20） |
|---|---:|---:|---:|---:|
| `alpha` | 27.94 ms | 29.62 ms | 31.17 ms | 20 |
| `keyword` | 28.28 ms | 29.19 ms | 29.66 ms | 20 |
| `文档` | 28.23 ms | 30.27 ms | 31.43 ms | 20 |
| `中文` | 42.38 ms | 42.97 ms | 43.02 ms | 20 |
| `english` | 42.87 ms | 45.41 ms | 47.74 ms | 20 |
| `中`（单字） | 42.10 ms | 43.09 ms | 43.17 ms | 20 |

- 启动到 `/readyz` 返回 200：**171 ms**。
- 负载后常驻内存（RSS）：**27,456 KB**。
- `acd.search_docs` 总大小：**17,506,304 bytes**；`acd reindex` 后不变，重建耗时 **2.169 s**。
- 全阶段错误数：**0**。

## 读取方式与限制

- 写入/更新吞吐受 Python 客户端每请求新建连接影响；服务端没有开启额外缓存。
- 搜索使用 PostgreSQL `pg_trgm`/`ILIKE`，单字中文会命中大量文档，表中只记录前 20 条
  命中的延迟；这不是相关性质量评测。
- 本基线只覆盖单节点、单库、本地磁盘；没有多副本、PITR 或跨区网络开销。
- 原始数据：`evidence/perf.json`、`evidence/perf-summary.json`、
  `evidence/perf-reindex.json`、`evidence/perf-inspect.json`。

复现：

```bash
GOTOOLCHAIN=go1.25.0 go build -o /tmp/acd ./cmd/acd
ACD_BIN=/tmp/acd \
ACD_TEST_DATABASE_URL='postgres://postgres@127.0.0.1:55432/acd_perf?sslmode=disable' \
  bash scripts/check-acd-perf.sh --evidence evidence
```
