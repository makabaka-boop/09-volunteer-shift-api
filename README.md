# 志愿者排班积分接口系统

纯后端 API 服务，使用 Go 编写并固定监听 `8114`，数据写入 SQLite。系统面向社区志愿者管理员、值班负责人和内部排班程序，管理志愿者、技能标签、班次、分配记录、积分流水和操作日志，统一 JSON 响应，删除采用软归档。

题目要点：从零构建一套轻量化纯 API 服务系统，完成志愿者建档、班次发布、人员分配、签到完成和积分统计。创建班次需校验名称非空、人数上限为正、开始时间不得早于当前时间、结束时间晚于开始时间；志愿者手机号做基础格式校验，归档人员不得被分配。同一志愿者在重叠时段最多参与 1 个班次，班次人数不得超过上限。签到、完成和积分发放写入审计日志，并建议在事务中处理状态与积分变化。统计接口返回今日班次、待签到名单、逾期未完成班次和积分排行。项目难度中等，总代码量控制在 3000 行以内。

## 迭代三：积分兑换模块

在原有志愿者/班次/积分能力之上新增**积分兑换**功能：管理员维护可兑换项目，志愿者申请兑换时扣减积分并生成兑换记录，管理员可标记已发放或取消。所有关键变更在事务中处理并写入 `audit_logs`，防止并发超卖与重复扣分。

### 数据结构（结构化 SQLite schema）

- `point_balances(volunteer_id, balance, updated_at)`：志愿者可用积分余额。`grant_points` 增加余额，兑换申请扣减，取消时恢复。
- `exchange_items(id, name, required_points, stock, enabled, note, deleted_at, created_at, updated_at)`：兑换项目。`enabled` 为启用状态（0/1），`deleted_at` 软归档。
- `exchange_records(id, volunteer_id, item_id, status, points_cost, note, created_at, updated_at)`：兑换记录。`status` 为 `pending`（待发放）/ `issued`（已发放）/ `cancelled`（已取消）。
- 部分唯一索引 `idx_exchange_pending_unique`：`UNIQUE(volunteer_id, item_id) WHERE status='pending'`，在数据库层面保证同一志愿者同一项目最多一条待发放记录。

### 并发安全

连接串启用 `_txlock=immediate`，使每个事务以 `BEGIN IMMEDIATE` 开始，在读取前即获取写锁，串行化“校验—扣库存—扣积分—建记录”整段流程；叠加部分唯一索引，从数据库层杜绝并发超卖与重复扣分。库存与积分扣减均带条件守卫（`stock>=1`、`balance>=?`），任何竞态下都不会变负。

### 错误响应

| 场景 | HTTP | message |
| --- | --- | --- |
| 志愿者不存在/已归档 | 404 | `volunteer_not_found` |
| 志愿者未启用 | 400 | `volunteer_disabled` |
| 项目不存在/已归档 | 404 | `item_not_found` |
| 项目未启用 | 400 | `item_disabled` |
| 库存不足 | 409 | `out_of_stock` |
| 积分不足 | 409 | `insufficient_points` |
| 已存在待发放记录 | 409 | `pending_exists` |
| 状态流转非法（如发放后取消） | 409 | `invalid_status_transition` |
| 记录不存在 | 404 | `record_not_found` |
| 校验失败（缺字段等） | 400 | `validation_failed` |

## 运行

```bash
go test ./...
DB_PATH=./data/shifts.db go run .
docker buildx build --platform linux/arm64,linux/amd64 -t shift-api:local .
docker run --rm -p 8114:8114 -v shift-data:/data shift-api:local
```

## 示例

```bash
curl http://localhost:8114/health
curl -X POST http://localhost:8114/api/shifts -H 'Content-Type: application/json' -d '{"name":"周末路口引导","actor":"admin","payload":{"slots":4}}'
curl 'http://localhost:8114/api/shifts?page=1&size=10&q=路口&sort=name'
curl -X POST http://localhost:8114/api/actions/assign_shift -H 'Content-Type: application/json' -d '{"actor":"admin","target_id":1,"note":"分配志愿者"}'
curl http://localhost:8114/api/stats
```

### 积分兑换示例

```bash
# 建志愿者并发放积分（target_id 为志愿者 id）
curl -X POST http://localhost:8114/api/volunteers -H 'Content-Type: application/json' -d '{"name":"张三","actor":"admin","payload":{"phone":"13800000000"}}'
curl -X POST http://localhost:8114/api/actions/grant_points -H 'Content-Type: application/json' -d '{"actor":"admin","target_id":1,"points":500,"note":"季度奖励"}'

# 管理员维护兑换项目
curl -X POST http://localhost:8114/api/exchange_items -H 'Content-Type: application/json' -d '{"name":"志愿T恤","required_points":100,"stock":10,"enabled":true,"note":"M码","actor":"admin"}'
curl 'http://localhost:8114/api/exchange_items?enabled=true'
curl -X PATCH http://localhost:8114/api/exchange_items/1 -H 'Content-Type: application/json' -d '{"name":"志愿T恤","required_points":80,"stock":5,"enabled":true,"note":"改价","actor":"admin"}'

# 志愿者申请兑换（扣减积分与库存，生成待发放记录）
curl -X POST http://localhost:8114/api/exchange_records -H 'Content-Type: application/json' -d '{"actor":"admin","volunteer_id":1,"item_id":1,"note":"兑换"}'

# 兑换记录筛选（按 volunteer_id / item_id / status / 申请日期范围）
curl 'http://localhost:8114/api/exchange_records?volunteer_id=1&status=pending&date_from=2026-01-01&date_to=2026-12-31'

# 管理员发放或取消（取消恢复库存与积分；已发放不可取消）
curl -X POST http://localhost:8114/api/exchange_records/1/issue -H 'Content-Type: application/json' -d '{"actor":"admin","note":"已发放"}'
curl -X POST http://localhost:8114/api/exchange_records/1/cancel -H 'Content-Type: application/json' -d '{"actor":"admin"}'

# 统计：热门兑换项目排行 + 积分消耗总量（嵌入 /api/stats 的 exchange 字段）
curl http://localhost:8114/api/stats
```

> `/api/stats` 在原有 `records` 分类汇总基础上，新增 `exchange` 字段：`top_items`（按兑换数量降序，排除已取消）、`points_consumed`（当前已扣减未恢复的积分总量）、`total_records`、`by_status`。原有资源/动作接口保持兼容。
