# 志愿者排班积分接口系统

纯后端 API 服务，使用 Go 编写并固定监听 `8114`，数据写入 SQLite。系统面向社区志愿者管理员、值班负责人和内部排班程序，管理志愿者、技能标签、班次、分配记录、积分流水和操作日志，统一 JSON 响应，删除采用软归档。

题目要点：从零构建一套轻量化纯 API 服务系统，完成志愿者建档、班次发布、人员分配、签到完成和积分统计。创建班次需校验名称非空、人数上限为正、开始时间不得早于当前时间、结束时间晚于开始时间；志愿者手机号做基础格式校验，归档人员不得被分配。同一志愿者在重叠时段最多参与 1 个班次，班次人数不得超过上限。签到、完成和积分发放写入审计日志，并建议在事务中处理状态与积分变化。统计接口返回今日班次、待签到名单、逾期未完成班次和积分排行。项目难度中等，总代码量控制在 3000 行以内。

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
curl -X POST http://localhost:8114/api/shifts -H 'Content-Type: application/json' -d '{"name":"周末路口引导","actor":"admin","payload":{"slots":4,"start_at":"2026-08-15T08:00:00Z","end_at":"2026-08-15T12:00:00Z"}}'
curl 'http://localhost:8114/api/shifts?page=1&size=10&q=路口&sort=name'
curl -X POST http://localhost:8114/api/actions/assign_shift -H 'Content-Type: application/json' -d '{"actor":"admin","shift_id":1,"volunteer_id":1,"note":"分配志愿者"}'
curl -X POST http://localhost:8114/api/actions/checkin_shift -H 'Content-Type: application/json' -d '{"actor":"self","assignment_id":1}'
curl -X POST http://localhost:8114/api/actions/complete_shift -H 'Content-Type: application/json' -d '{"actor":"admin","assignment_id":1}'
curl -X POST http://localhost:8114/api/actions/grant_points -H 'Content-Type: application/json' -d '{"actor":"admin","volunteer_id":1,"amount":10,"assignment_id":1}'
curl http://localhost:8114/api/stats
```

## 迭代二：补录签到

已分配但未签到的分配，可由管理员补录签到时间、原因与操作人。补录成功后分配视为已签到（来源标记为 `makeup`），可继续完成班次并发积分。补录时间必须落在班次开始前 30 分钟至结束后 2 小时内；原因非空且不超过 200 字；已完成或已取消的分配不可补录。所有补录写入审计日志。

```bash
# 补录签到（assignment_id 必须处于 assigned 状态）
curl -X POST http://localhost:8114/api/actions/makeup_checkin \
  -H 'Content-Type: application/json' \
  -d '{"actor":"admin_a","assignment_id":2,"checkin_at":"2026-08-15T08:05:00Z","reason":"设备故障未能签到，由负责人补录"}'
```

```bash
# 班次详情会返回 assignments 列表，每条带 checkin_source（normal / makeup）
curl http://localhost:8114/api/shifts/1

# 签到列表按来源筛选
curl 'http://localhost:8114/api/checkins?source=makeup'
curl 'http://localhost:8114/api/checkins?source=normal'

# 统计接口返回本月补录次数与按操作人汇总的补录记录数
curl http://localhost:8114/api/stats
```

补录校验规则与错误响应：

| 场景 | HTTP | message |
| --- | --- | --- |
| 补录时间超出 `[开始-30m, 结束+2h]` | 400 | `validation_failed` |
| 原因为空或超过 200 字 | 400 | `validation_failed` |
| 分配已完成 / 已取消 / 已签到 | 409 | `conflict` |
| 班次未配置开始/结束时间 | 400 | `validation_failed` |
| 分配不存在 | 404 | `assignment_not_found` |
