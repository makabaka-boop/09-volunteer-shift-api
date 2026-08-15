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
curl -X POST http://localhost:8114/api/shifts -H 'Content-Type: application/json' -d '{"name":"周末路口引导","actor":"admin","payload":{"slots":4}}'
curl 'http://localhost:8114/api/shifts?page=1&size=10&q=路口&sort=name'
curl -X POST http://localhost:8114/api/actions/assign_shift -H 'Content-Type: application/json' -d '{"actor":"admin","target_id":1,"note":"分配志愿者"}'
curl http://localhost:8114/api/stats
```

## 技能认证

认证接口使用 `YYYY-MM-DD` 日期和 `初级`、`中级`、`高级`三个等级。班次通过 `payload.required_skill_id` 与 `payload.min_skill_level` 声明技能要求，分配动作同时传入班次和志愿者编号。

```bash
curl -X POST http://localhost:8114/api/certifications -H 'Content-Type: application/json' -d '{"volunteer_id":4,"skill_id":1,"level":"中级","certified_at":"2026-08-01","expires_at":"2027-08-01","note":"现场考核通过","actor":"admin"}'
curl 'http://localhost:8114/api/certifications?volunteer_id=4&skill_id=1&level=中级&valid=true'
curl -X POST http://localhost:8114/api/shifts -H 'Content-Type: application/json' -d '{"name":"应急服务","actor":"admin","payload":{"required_skill_id":1,"min_skill_level":"中级"}}'
curl -X POST http://localhost:8114/api/actions/assign_shift -H 'Content-Type: application/json' -d '{"actor":"admin","target_id":5,"volunteer_id":4,"note":"分配志愿者"}'
```
