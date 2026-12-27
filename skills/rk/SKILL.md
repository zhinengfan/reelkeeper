---
name: rk
description: 用 ReelKeeper 查询业务状态、解释某一集、按已授权范围调整保存任务或切换下载器，维护配置和媒体库时保留所需备份。
---

# ReelKeeper 日常操作

用户已完成初始化时，在工具环境里运行 `rk agent status --json`。从结果取得 `revision`、`running_revision`、`downloaders` 和 `business_health`。面板可以保持关闭。只使用用户授权的范围。无需向用户索取令牌、私有配置、日志或数据库。

- 解释某一集先执行 `rk agent preview --action why --tmdb 123 --season 2 --episode 3 --json`，换成实际作品和季集。用 `why.reason`、`why.next_step` 和可用的 `why.next_check_at` 说明阻塞原因、下一步和核对时间。按 `why.instance_id` 找原实例。若 `why.submission_state` 为 `unknown`，只核对本次尝试，不改用新默认下载器重发。
- 将单个变更写入自己的 JSON 草稿。用 `rk agent preview --stdin --base-revision "$rev" --request-id "$req" --json < change.json` 核对范围。执行已获准的变更时用 `apply` 替换 `preview`，其他参数和草稿保持相同。执行后复查。仅写文件不会提交。
- 已验证的下载器用 `{"default_downloader_id":"office"}` 切换。单集提交用 `{"action":"submit","tmdb":123,"season":2,"episode":3}`。仅在用户要求整季时省略集号。暂停或重试用 `pause` 或 `retry` 并附 `job_id` 和最新 `if_version`。改偏好用 `{"action":"preference","preferred":"1080p"}`。
- 版本冲突先重新查询。回执不明先核对任务，保留原编号，避免重复提交。缺授权、变更账号、挂载、扩大范围或接管旧收藏，交给用户从本机终端打开 `rk panel open` 处理。不要尝试读取服务私有卷或改用管理命令绕过限制。
- 管理员明确授权直接维护时，修改配置优先用 `rk rules apply`。实际替换和 `rk rules rollback` 自动保留旧版本。常规操作无需预先复制整个数据库。升级、迁移或用户明确要求的备份按相应恢复方案保留。
- 任务结束时只清理本次自己创建、已不再需要的临时副本和候选文件。保留用户要求的产物、待验收证据、rk 管理的备份和来源不明的文件。

更多示例见[受限入口与草稿格式](../../docs/agent.md)。
