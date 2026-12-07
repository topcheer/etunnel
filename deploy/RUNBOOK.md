# etunneld 生产部署 Runbook（t.etun.uk / 104.168.30.122）

> 维护席位：et-ops/server-ops。本文件固化标准换装流程，任何生产部署按此执行并追加部署记录。

## 0. 前置与纪律

- 生产服务器：`root@104.168.30.122`，服务目录 `/opt/etunnel/`，systemd 单元 `etunneld`。
- 对外入口：`https://t.etun.uk/`（443），本机同时监听 80/443。
- 值班纪律（不可违反）：
  1. 一切生产改动**先备份、可回滚**，再动真实文件；
  2. 变更后必须完成**四件验证 + 60s 错误观测**（见 §4/§5）；
  3. **绝不深夜无备份换装**；
  4. prod 服务器 ssh 仅在任务契约明示时使用，不做计划外操作；
  5. 生产 `SESSION_SECRET` 必须设置且保持稳定（同一把 key 管 OAuth 会话 cookie + `resumeToken` HMAC）：换了或丢了，重启后全员登出、断线重连只能拿到新随机子域；
  6. **发版 tag 推送账号**：打 `vX.Y.Z` tag 的 `git push` 必须用 **topcheer** 账号（推前 `gh auth status` 确认）——JSR 按 triggering actor 鉴权，`ggaidev` 不是 `ggcode` scope 成员，用它推 tag 会让 publish-jsr 报 `actorNotScopeMember`（v1.7.35 实证）。若已误推：**`gh run rerun --failed` 无效**（rerun 保留原 actor=ggaidev），正确做法是切到 topcheer（`gh auth switch -u topcheer`）后删掉并重推**同一个** tag 对象（`git push origin :refs/tags/vX.Y.Z && git push origin refs/tags/vX.Y.Z`）——**能不移动就不移动**：SwiftPM 消费者的 `Package.resolved` 会钉住 tag 的 commit，移动后报 `Revision … does not match previously recorded value`（v1.7.36 实证，需用户删 Package.resolved 重解析）；只有在确认**零发布产物**时才可移动。注意删 tag 会**连带删除 GitHub Release 对象**，重推后用 `gh release create vX.Y.Z --verify-tag --latest --notes-file <CHANGELOG 段>` 重建。

7. **客户端版本门禁的上线顺序**：自 `server/client_version.go` 起，服务端会按 `hello.version` 拒绝落后超过 `-client-version-lag`（默认 10）个 patch 的 SDK（错误码 `client_outdated`）。**启用门禁的服务端必须在带 `version` 上报的 SDK 发布之后再部署**（否则所有旧 SDK 一律被拒）；构建必须经 `make build` / 带 `-X github.com/topcheer/etunnel/server.Version=$(cat VERSION)` 的 ldflags（下方命令已含），启动日志应有 `client version policy: enabled (...)`；需要临时关闭时加 `-client-version-lag -1`（或回滚到无注入的 dev 构建自动关闭）。

7. **发版频率**：一天内不要超过 **12 个 tag**——pub.dev 对每包每日发布限额 12 次，超出后 `publish-dart` 拒发（v1.7.49 实证，需次日 rerun --failed）；小时级发版前先核当日已发数量。

## 1. 构建（本地，可复现）

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags "-s -w -X github.com/topcheer/etunnel/server.Version=$(cat VERSION)" -o etunneld ./cmd/etunneld
./etunneld -version    # 期望 etunneld <VERSION>，而非 dev（dev = 版本门禁自动关闭）
shasum -a 256 etunneld   # 记录完整 sha256，写入下方部署记录表
```

网站（落地页 / pricing / llms.txt / 品牌静态资源）全部由 `etunneld` 二进制提供：HTML 与多语言文案在 Go 源码里，`assets/` 顶层的五个品牌文件（icon.svg、logo.svg、og-image.png、hero-loop.mp4/webm）`go:embed` 进二进制——**换装二进制即发布网站，不再需要 scp assets/**。`./assets` 或 `/opt/etunnel/assets/` 目录若存在仍优先（本地覆盖/热替换用），不再是必需项；新增品牌文件必须同时加进 `assets/assets.go` 的 embed 列表（`TestBrandAssetsEmbeddedAndServed` 会守住）。

## 1b. 离线 IP 库（可选，一次性；telegram 推送带地区）

```bash
# 官方 ip2region v4 xdb（Apache-2.0，~11MB，纯离线，不外发访客 IP）
curl -L -o /var/lib/etunnel/ip2region_v4.xdb \
  https://raw.githubusercontent.com/lionsoul2014/ip2region/master/data/ip2region_v4.xdb
```

systemd 单元加 `--geoip-db /var/lib/etunnel/ip2region_v4.xdb`（IPv6 另加 `--geoip-db6 ..._v6.xdb`）。文件缺失/版本不符会在**启动时**报错而不是静默失效；验收：启动日志含 `geoip: ip2region loaded (v4)`，部署后首条 🚇 推送 ip 后带 `(国家 · 省 · ISP)`。更新库 = 覆盖文件 + restart。

## 2. 传输与远端核对

```bash
scp etunneld root@104.168.30.122:/opt/etunnel/etunneld.new
ssh root@104.168.30.122 'sha256sum /opt/etunnel/etunneld.new'
```

远端 sha256 与本地**一致**才允许进入换装；不一致立即停，排查传输/架构。

## 3. 换装（备份 → 替换 → 重启）

```bash
ssh root@104.168.30.122
cd /opt/etunnel
cp -a etunneld etunneld.bak-pre<N>-<date>    # <N>=递增序号, <date>=YYYYMMDD
mv etunneld.new etunneld
systemctl restart etunneld
```

## 4. 四件验证（全部通过才算成功）

1. `systemctl is-active etunneld` → `active`
2. `ss -tlnp` 确认 443 与 80 均在监听
3. `curl -k https://127.0.0.1/` → HTTP 200（本机回环）
4. `curl https://t.etun.uk/` → HTTP 200（公网真实链路）

## 5. 观测 60s

```bash
sleep 60 && journalctl -u etunneld -p err --since '-70s'
```

无新增 err 级日志即为稳定；有新增则立即按 §6 回滚并记录。

## 6. 回滚

```bash
cd /opt/etunnel
mv etunneld.bak-pre<N>-<date> etunneld
systemctl restart etunneld
```

回滚后重跑 §4 四件验证 + §5 观测，确认恢复。

## 部署记录（追加制）

| 时间 (CST) | 版本 | sha256 | 验证 | 结果 |
| --- | --- | --- | --- | --- |
| 2026-11-21 13:06 | 7fc001a | 48e5be13dfc484cb365bd47b79918a4e71520c5897574df539e5135b9358a871 | 四件全过：is-active / 443:80 监听 / 本机 `-k` 200 / 公网 t.etun.uk 200；60s err 观测无新增 | 成功，会话恢复正常 |
| 2026-11-21 16:29 | e899c0d (main, PR #290) | 98bea90c74afd9e416ec8893ba026cbaa96eb0a9380cde767e77392b5faa047a | 四件全过：is-active / 443:80 监听（pid 3472742）/ 本机 `-k` 200 / 公网 t.etun.uk 200；皮肤验收：home f8f3e7×4 + /login f8f3e7×2，旧色 0b0e14×0；60s err 观测无新增；守卫测试 `TestReconnectKeepsSubdomainAcrossServerRestart` PASS | 成功，warm paper 皮肤上线，备份 `etunneld.bak-pre291-20261121`，现有会话无缝续接 |
| 2026-11-21 17:42 | 9a71dcd (main, PR #298) | 4079925f392989bef4429c571f9ee5a201c4afb6a041f1fc0aaf6c1cc26ada65 | 四件全过：is-active / 443:80 监听（pid 3504919）/ 本机 `-k` 200 / 公网 t.etun.uk 200；功能验收：`agentprompt`×3（≥1）；回归：warm paper f8f3e7×5 仍在；60s err 观测无新增；守卫测试 PASS | 成功，AI Agent 提示词区块上线，备份 `etunneld.bak-pre298-20261121`（#293/#294 SEC 修复合入后另轮部署） |
| 2026-11-21 17:50 | 36ccc54（构建自 main HEAD a24a750，= 36ccc54 + docs-only #300，二进制等价） | 33ffb63abe7987920857bddfd02f99e98eef1e4a9181df3707276b72ca55139b | 四件全过：is-active / 443:80 监听（pid 3508333）/ 本机 `-k` 200 / 公网 t.etun.uk 200；双项验收：`agentprompt`×3 + `f8f3e7`×5；60s err 观测无新增；`go test ./server/` PASS（8.05s）；SEC 板单补验：伪造 `Origin: https://x.t.etun.uk` POST /me/reset → **403**（#297 CSRF 实锤）；#292 过渡：部署以来 resume 日志仅 1 行且为成功恢复，无 rejected | 成功，agent 区块 + SEC 三连 #292/#293/#294 一轮全包，备份 `etunneld.bak-pre36ccc54-20261121`（9a71dcd），安全债清偿 |
| 2026-11-22 02:52 | 844a508（main，#315/#312 resume 配额 TOCTOU + #316 telegram 隧道通知） | a426b1eac562e6548744b71dc113ef53c7eb0ddbc1e61d0f9170ac3e929281d5 | 四件全过：is-active / 443:80 监听（pid 3745813）/ 本机 `-k` 200 / 公网 t.etun.uk 200；60s err 观测无新增；`go test ./server/` PASS（16.7s，含 `TestNotifyTunnelOpen`）；tg：启动即 `telegram: admin bot enabled (chat 1392210972)`（13:52:30 EST），部署后 13:53:42 / 13:54:26 EST 两次外部新隧道 open 已异步触发 🚇 推送（回执见 admin chat）；ops 自测隧道被两出口 IP（172.245.45.207 / 104.168.30.122）`too_many_tunnels` 免费配额挡下（队友并发测试占用）；SESSION_SECRET 未动 | 成功，#312 TOCTOU 修复 + notifyTunnelOpen 上线，备份 `etunneld.bak-pre844a508-20261121` |
| 2026-11-22 15:42 | 526f83e（main HEAD，#326 官网打点 squash 提交） | 87e35fd6643b6954e9de2a91d39ad2a5141cde1b241ad41f9e8e33e43d746f0b | 四件全过：is-active / 443:80 监听（pid 4079857）/ 本机 `-k` 200 / 公网 t.etun.uk 200；打点验收：首页 `analytics.ggcode.dev/script.js`×1 且 `data-website-id="34638151-6e32-421d-bfe0-a364824539b9"`；负例：随机不存在子域 404 页 analytics×0（租户页不打点）；60s err 观测无新增；`go test ./server/` PASS（16.8s，含 `analytics_inject_test.go`） | 成功，官方页打点上线，备份 `etunneld.bak-pre526f83e-20261122`（844a508） |
| 2026-11-22 15:51 | e5b5862（main，#325 审查修复批 + #324 SDK/协议语义 + #327 DNT/隐私政策） | 91304c49482337cf35d4b07e0abc288e47f237882d5529fff90097b3f1d28794 | 四件全过：is-active / 443:80 监听（pid 4083757）/ 本机 `-k` 200 / 公网 t.etun.uk 200；验收：①首页 `data-do-not-track="true"`×1（上轮缺口补齐）；②/privacy 200 且 analytics 提及×2；③60s err 无新增；④tg `admin bot enabled (chat 1392210972)`（02:51:18 EST）；`go test ./server/` PASS（19.6s） | 成功，DNT+隐私政策与审查修复批上线，备份 `etunneld.bak-pree5b5862-20261122`（526f83e） |
| 2026-11-22 17:34 | 514ef9a（main，#333/#331 resume TOCTOU 收口+清扫批 + #332/#330 SDK 升级流泄漏回收） | e97bacc4f1d13a7e9d800486906f346bf9c3e7440142c5f8c40dbe96909131ab | 四件全过：is-active / 443:80 监听（pid 4128743）/ 本机 `-k` 200 / 公网 t.etun.uk 200；验收：①60s err 无新增；②tg `admin bot enabled`（04:34:10 EST）；③重启后随机子域 resume×2（divine-bison-2hc6qf / gilded-linx-kq49mx）；④打点回归 script.js×1 + DNT×1；`go test ./server/ ./sdk/` PASS（20.2s / 14.4s） | 成功，复查修复批上线，备份 `etunneld.bak-pre514ef9a-20261122`（e5b5862） |
| 2026-11-22 22:15 | aa88bd5（main，v1.7.29；#339 计数器漂移 + #340 TDZ/RST + #341/#342 十 SDK proto gate） | 5ca43ffcc6a9104bc3918083678f20c456fbb38e8da45a0d35f4dfc2cda06c7b | 四件全过：is-active / 443:80 监听（pid 56581）/ 本机 `-k` 200 / 公网 t.etun.uk 200；验收：①60s err 无新增；②tg `admin bot enabled`（09:15:13 EST）；③打点回归 script.js×1 + DNT×1（裸 grep 实证，一次 0 为命令引号伪影）；④配额路径活体实测：ops 测试隧道 opal-juniper-vsqmmw 开通→打洞 200→正常关闭，另重启回落波 4 例新开；resume 路径：根包守卫测试 PASS + 老会话（>30min TTL）token 到期被拒后全部优雅回落新随机子域（预期语义）；`go test ./server/ ./sdk/` PASS（20.7s / 13.7s） | 成功，三验修复批+SDK gate 上线，备份 `etunneld.bak-preaa88bd5-20261122`（514ef9a） |
| 2026-11-23 00:18 | 5c064f3（main，#346 tg 无参可点按命令列表 + #347 README 补记） | 891802a7a3014c78584f50252913947b83d45dd18721d696db9683452f684dc1 | 四件全过：is-active / 443:80 监听（pid 110464）/ 本机 `-k` 200 / 公网 t.etun.uk 200；健康：公网 `/healthz` 200（本机 127.0.0.1 Host 走代理 404 属 Host 路由行为）；tg：admin bot enabled（11:18:32 EST）；#346 生效实证：部署二进制 strings 含 `tap a tunnel to`×1、`no live tunnels`×2，tg 命令族单测全 PASS（TestTelegramCommandDispatch 等）；60s err 无新增；`go test ./server/` PASS（20.7s） | 成功，tg 可点按管理命令上线（交互回执待 leader 在 admin chat 点按 /kick 确认），备份 `etunneld.bak-pre5c064f3-20261122`（aa88bd5） |
| 2026-11-23 05:24 | v1.7.30（tag 947844c → commit 37bbd6f "release: v1.7.30 (#374)"，级联踢会话 SEC 批） | 38ca1d1d0035fe8ab6b09024d19a02421909ac8118c835e9dc6397c4e1107d29 | 四件全过：is-active / 443:80 监听（pid 244079）/ 本机 `-k` 200 / 公网 t.etun.uk 200；验收：①部署二进制 strings 含 `token revoked during connect`×1 + `account deleted by admin`×1（kick reason 实证）；②tg `admin bot enabled (chat 1392210972)`（16:25:01 EST）；③打点回归 script.js×1 + DNT×1；④无参 /kick 可点按列表代码路径在位（tg 命令族单测 PASS，见 #346/#367）；60s err 无新增；`go test ./server/ ./sdk/` PASS（19.6s / 14.0s） | 成功，v1.7.30 SEC 批上线，备份 `etunneld.bak-pre947844c-20261123`（5c064f3） |
| 2026-11-23 06:0x | v1.7.30 tag 移动勘误（无部署动作） | — | tag `v1.7.30` 由 947844c→37bbd6f **重打到 7ba69ae**（= main HEAD，含 #376 testtools gofmt + #377 SDK 版本戳）以通过 sdk-packages 版本门；`git diff 37bbd6f 7ba69ae -- server cmd protocol sdk/` 为空 → 生产二进制（37bbd6f 构建，sha256 38ca1d1d…）与现 tag 内容等价，registry 发布自 7ba69ae | **流程违规记录**：已发布 tag 不可移动（leader 已否决）；结果因内容等价被接受，不再回退。规则：发版 PR 一律 leader 留审，版本门 `--check` 全绿输出贴 PR body 作为合并前置 |
| 2026-11-23 22:21 | v1.7.33（tag→commit ee99811，/24 突发守卫 #399 + v1.7.32 批 #390/#391/#392/#397） | 5d9cb6079b8b36a4ba9f5e0b4eff27808dacbcf515f5c8d046d5964d81ad581b | 四件全过：is-active / 443:80 监听（pid 688134）/ 本机 `-k` 200 / 公网 t.etun.uk 200；tg `admin bot enabled (chat 1392210972)`（09:21:47 EST）；活体匿名隧道：`hidden-lagoon-d8z4ym` 开通→公网 200→正常关闭（配额/open/代理路径），他人长连接 `ember-lemur` 在新 pid 重连成功；/bursts 新命令：二进制 strings `no network is throttled`×2 + `/bursts`×2，`TestIP24AdminCommands` PASS（交互回执需 admin 客户端）；#399 守卫活体实证：ops 出口连开被新文案 `too many new tunnels from your network, retry in a minute` 拦截；60s err 无新增；`go test ./server/` PASS（46.3s，/24 守卫 7 用例全绿） | 成功，v1.7.33 上线，备份 `etunneld.bak-preee99811-20261123`（v1.7.30） |
| 2026-11-23 23:51 | v1.7.34（main 3c53936；§1b 离线 ip2region + --geoip-db + 推送地区标签，PR #402/#403） | 11561eda4ae3a56f2eb72bae2941fe079e4190a90e63b48960ab815cd5f5253d | §1b：`/var/lib/etunnel/ip2region_v4.xdb` 11,123,810 B（>10MB）；unit 备份 `etunneld.service.bak-20261123` + ExecStart 追加 `--geoip-db` + daemon-reload；四件全过：is-active / 443:80 监听（pid 727769）/ 本机 `-k` 200 / 公网 200；启动日志 `geoip: ip2region loaded (v4) - region labels on telegram pushes`；tg `admin bot enabled`（10:51:36 EST）；活体隧道 `atomic-condor-kd7tvk` 开通→200，触发 🚇 推送（来源 104.168.30.122，prod 同份 xdb 离线复现后缀 `(United States · New York · Buffalo)`）；**注**：换装窗口两次启动 `run: context deadline exceeded` 自动重启（依赖 10s 超时；旧二进制重启前已报 ledger deadline，非 geoip 问题），第三进程 10:51:31 EST 起稳定 NRestarts=2；60s err 无新增；`go test ./server/` PASS（30.3s，geoip 6 用例全绿） | 成功，v1.7.34 上线，备份 `etunneld.bak-pre3c53936-20261123`（v1.7.33）+ unit 备份 `etunneld.service.bak-20261123` |
| 2026-11-24 06:46 | v1.7.35（main 965a366；#408 ledger 韧性 + #406 测试修复） | 8cc18a2410c0b503b1d68768e901600cfc189a31f3a0b685d33fe3f7e46cf8ce | 四件全过：is-active / 443:80 监听（pid 911585）/ 本机 `-k` 200 / 公网 200；①`NRestarts`=0（换装后即时与 60s 复核均为 0，无崩溃循环）；②`/stats` 三字段原文：`{"ledger_mode": "pg", "ledger_failed_total": 0, "ledger_reconnects": 0}`；③启动即 pg 模式、无 `DEGRADED`（journal-only 路径未触发，不适用）；④tg `admin bot enabled (chat 1392210972)`；⑤`geoip: ip2region loaded (v4)`；60s err 无新增；10min `ledger_failed_total` 增量 = **0**（T+10m20s 采样 17:56:52 EST：仍 `{"ledger_mode":"pg","ledger_failed_total":0,"ledger_reconnects":0}`，journal `ledger .* failed` 0 条，NRestarts=0；基线 #407 ≈3/h）；`go test ./server/` PASS（31.4s，Ledger407 韧性 6 用例全绿） | 成功，ledger 韧性上线，备份 `etunneld.bak-pre965a366-20261124`（v1.7.34） |
| 2026-11-26 08:31 | v1.7.40（tag 50dd08e；ldflags 注入 server.Version=1.7.40，首个带**客户端版本门禁**的服务端；含 #408 ledger 韧性） | 1151b2868f1b7bc8227ebda508691c1a37e0969c5645b68d102fad4709a31bb8 | 四件全过：is-active / 443:80 监听（pid 2223770）/ 本机 `-k` 200 / 公网 200；60s 零 err、ledger_failed_total=0（pg）。门禁验收：① 启动日志 `client version policy: enabled (max lag 5, SDK >= 1.7.35)`；② /stats server_version=1.7.40、lag=5；③ 无 version 的 hello → `client_outdated`，消息含 https://github.com/topcheer/etunnel ；④ 当前 SDK（node 1.7.48）连生产拿到 TUNNEL_URL | 成功（备份 etunneld.bak-pre1740-20261126） |
| 2026-11-26 09:03 | v1.7.49（tag 641da34；PR #445 Open Graph/Twitter 卡片 + 1200×630 预览图 + 全站文案 22 个 SDK；门禁 floor 随之前移到 **1.7.44**） | 420f20adb1b4c166682ded9183039d56a988f842eefa4113d491a6bc6070d494 | 四件全过：is-active / 443:80 监听（pid 2237184）/ 本机 `-k` 200 / 公网 200；60s 零 err、ledger_failed=0。OG 验收：首页 og:image= https://t.etun.uk/assets/og-image.png（200 image/png 1200×630，sha adbfa214…）、canonical、twitter:card，en/zh-CN 文案 22 个 SDK，别名域 t.ggcode.uk 指向 canonical；门禁：无版本/1.7.43 拒（含 URL），1.7.44 与 1.7.49 通；已发布 npm 1.7.49 空缓存安装 + CLI 连生产成功。**首次部署需同步复制 assets/og-image.png 到 /opt/etunnel/assets/** | 成功（备份 etunneld.bak-pre1749-20261126）；pub.dev 因日限额待补发，ohpm 待令牌 |
| 2026-11-26 11:10 | v1.7.50（tag df57c73；PR #446 SEO/GEO：真 robots/sitemap/llms/favicon、可索引语言 URL + hreflang、JSON-LD、SSR FAQ、基域名软 404 修复；门禁 floor **1.7.45**） | 2e4fe24711aaf798f63602275e5ad4c6c150bbccf630a1967b2d0cbd22c8afbd | 四件全过（TLS dns 模式启动约 5s 后 443/80 就绪，首 3s 探测为 000 属正常）；60s 零 err、ledger_failed=0。SEO 验收：/robots.txt text/plain、/sitemap.xml 12 loc、/llms.txt、/favicon.ico 301、/nope /admin /zh/anything → 404 noindex、/zh/ lang=zh-CN + 12 hreflang + canonical 自身、JSON-LD 4 类可解析、/ar/ rtl、/ 仍按 Accept-Language 协商、/login 仍 noindex。全量验证：15/16 registry 到 1.7.50（pub.dev 日限额待补发，ohpm 待令牌）；门禁边界 1.7.44 拒 / 1.7.45 通；已发布 npm 1.7.50 空缓存安装 + CLI 连生产成功 | 成功（备份 etunneld.bak-pre1750-20261126） |
| 2026-11-26 11:22 | v1.7.51（tag f7a5969；PR #447：client_outdated 文案 Upgrade 地址改为 https://etun.uk、每次版本拒绝写日志、22 个 SDK 错误页脚链接；门禁 floor **1.7.46**） | 本机 sha 核对一致（linux/amd64，-X server.Version=1.7.51） | 四件全过；60s 零 err、ledger_failed=0。线上实测：无版本 hello → client_outdated，message 含 `Upgrade: https://etun.uk`；日志出现 `client_outdated from <ip>: client="etunnel-node/1.7.35" version="" (floor 1.7.46)`。顺带发现并处理：/opt/etunnel/etunnel 是 11-07 的旧 CLI（client etunnel-cli/1.0，不上报 version）→ 本机 6 次被拒；已用 v1.7.51 重建替换（备份 etunnel.bak-cli-20261126），实测可建隧道。门禁矩阵实测：无版本/1.7.45 拒，1.7.46/1.7.49 通；已发布 npm 1.7.50 CLI、PyPI 1.7.50、仓库 Go SDK 均能端到端穿隧道 | 成功（备份 etunneld.bak-pre1751-20261126） |
| 2026-11-27 10:12 | v1.7.52（tag a6dbea8；PR #448：Telegram 错误脱敏（token 不进 journal）、getUpdates 轮询失败限频日志 + 恢复日志、关机取消不记故障；门禁 floor **1.7.47**）。**前置事故**：11-26 19:08 EST 起全机 DNS 失败 14h（Telegram 管理命令全部无响应、Stripe/PayPal API 调用失败；入站隧道正常所以看起来像没炸）。根因：`warp-svc`（处于手动断开、一直重连）泄漏 ~28,000 个 UDP socket（到 162.159.197.2:443/500/1701）占满 32768-60999 临时端口，任何新建 UDP socket（DNS 查询）都失败；dig 偶然拿到空闲端口所以显得正常，TCP DNS 一直正常。处置：`systemctl restart warp-svc` 立即释放端口恢复 DNS（用户确认已不再用 WARP，随后 `systemctl disable --now warp-svc`，nft 表 inet cloudflare-warp 已清理；同日 ggops_homeops 再按用户指令把 cloudflare-warp 从三台 VPS（含 .122）整体 purge：包 / unit / CLI / sysctl / 日志全清，UDP socket 稳定在 67，ip_forward 等转发项复测无影响）。| 本机 sha 核对一致（linux/amd64，-X server.Version=1.7.52） | 四件全过；60s 零 err、ledger_failed=0、无 telegram 失败行；bot 到 149.154.166.110:443 的长轮询连接在跑；UDP socket 67、DNS 正常 | 成功（备份 etunneld.bak-pre1752-20261127） |
| 2026-11-29 21:14 | v1.7.53（tag f2658c0；PR #449：SDK edge liveness probe `/.well-known/etunnel-health` ×22 SDK + Host/X-Forwarded-Host parity + TS supervisor resumeToken / Python close() 死锁修复；门禁 floor **1.7.48**） | 488cea13d1c017822ba538852a33f4ce48fad39f15e501018f021661fa34e5ef（两次独立构建 sha 一致，-X server.Version=1.7.53） | 四件全过：is-active / 80:443 监听（pid 2898159）/ 本机 `-k` 200 / 公网 t.etun.uk 200；启动日志 `client version policy: enabled (max lag 5, SDK >= 1.7.48)` + `telegram: admin bot enabled` + `geoip loaded (v4)`；60s 零 err、NRestarts=0、ledger failed 0；bot 到 149.154.166.110:443 长轮询在跑；**新端点验收**：活跃隧道 `bitter-meadow-cbx6xx`/.well-known/etunnel-health → `200` + `X-Etunnel-Edge: 1`，已关闭隧道 → `404` + `X-Etunnel-Edge: 1`；`client_outdated` 拒绝照常（floor 1.7.48，预期）。registry：15/17 job 成功（npm/PyPI/crates/Hex/RubyGems/NuGet/CLojars/LuaRocks/JSR/Dart/Android/Maven kotlin+scala）；**publish-central（Java Maven）失败**：`Etunnel.java:112 error: malformed HTML`（javadoc 里未转义的 `<welcome.hostname>`，#449 引入）→ Maven Central 1.7.53 未发布，需修 javadoc 后发 1.7.54（tag 不可移动）；publish-ohpm 待令牌（预期） | 成功（备份 etunneld.bak-pre1753-20261129 = v1.7.52） |
| 2026-11-29 21:44 | v1.7.54（tag 5f288e3 → commit 20049d9 "release: v1.7.54"；PR #450：javadoc 转义 `<welcome.hostname>` + `make verify` 新增 `javadoc -Xdoclint:all` 门禁，Maven Central 补发；无服务端代码变更；门禁 floor 随版本自动前移到 **1.7.49**） | ce0e29a1af0d0dd474396a7e904b097ead85e465501f0c03e57bd6322a3489ea（两次独立构建 sha 一致，-X server.Version=1.7.54） | 四件全过：is-active / 80:443 监听（pid 2898567）/ 本机 `-k` 200 / 公网 t.etun.uk 200；`etunneld -version` = `etunneld 1.7.54`；启动日志 `client version policy: enabled (max lag 5, SDK >= 1.7.49, download https://etun.uk)` + `telegram: admin bot enabled` + `geoip loaded (v4)`；60s（T+79s）零 err、NRestarts=0、ledger failed 0；bot 到 149.154.166.110:443 长轮询在跑；edge-health：journal 内 4 个已关闭隧道 → `404` + `X-Etunnel-Edge: 1`，用 ops CLI 临时开通活跃隧道 `cosmic-gazelle-h5n4gt` → `200` + `X-Etunnel-Edge: 1`（经隧道 GET / 200），关闭后复测 `404`；`client_outdated` 照常（floor 1.7.49，预期）。registry：**16/17 job 成功，publish-central（Java Maven）成功**（javadoc jar 正常生成，BUILD SUCCESS；repo1.maven.org 1.7.54 pom/jar/javadoc/sources 全 200，1.7.53 仍 404 属预期），npm/PyPI/crates/Hex/RubyGems/NuGet/Clojars/LuaRocks/JSR/Dart/Android/Maven kotlin+scala 全部成功，npm `@easytunnel/et-sdk` 已到 1.7.54；publish-ohpm HTTP 400 待令牌（预期） | 成功（备份 etunneld.bak-pre1754-20261129 = v1.7.53） |
| 2026-11-29 23:17 | v1.7.55（tag 8203963 → commit ae9529a "release: v1.7.55"；PR #451：客户端版本门禁默认 max lag 5→**10**（`-client-version-lag` / env `ETUNNEL_CLIENT_VERSION_LAG`，`-1` 关闭），floor 1.7.49→**1.7.45**） | b10533c45be5817f07c71f2ee486737795d1291e4c8851682f726c80d05f03c5（两次独立构建 sha 一致，-X server.Version=1.7.55） | 四件全过：is-active / 80:443 监听（pid 2900123）/ 本机 `-k` 200 / 公网 t.etun.uk 200；`etunneld -version` = `etunneld 1.7.55`；启动日志 `client version policy: enabled (max lag 10, SDK >= 1.7.45, download https://etun.uk)` + `telegram: admin bot enabled` + `geoip loaded (v4)`；**门禁验收**：`/stats`（admin 127.0.0.1:9090，X-Admin-Token）`server_version: 1.7.55`、`client_version_lag: 10`；A/B 实证：用 tag v1.7.47 构建的 Go CLI（低于旧 floor 1.7.49、高于新 floor 1.7.45）连生产成功拿到 `ferny-cinder-6jcn6c`（1.7.54 下必被拒）；`client_outdated` 重启前/后 10min 均 19 行，全部为无版本号的 `etunnel-cli/1.0`（floor 变化对无版本客户端无影响，预期）；启动时 PG 迁移超 10s 一次 `DEGRADED to journal-only`，32s 后 `RECOVERED`（ledger_mode=pg，ledger_failed_total=0，ledger_reconnects=1，与 v1.7.34 换装窗口同款启动时序）；60s（T+57s）零 err、NRestarts=0；重启后 10min 零 err；bot 到 149.154.166.110:443 长轮询在跑；edge-health：已关闭隧道 `rapid-llama-mmpe56` → `404` + `X-Etunnel-Edge: 1`，ops CLI 临时开通 `fabled-gazelle-bqa6f3` → `200` + `X-Etunnel-Edge: 1`（经隧道 GET / 200），关闭后复测 `404`。registry：**16/17 job 成功**，publish-central（Java Maven，repo1 1.7.55 pom/jar/javadoc/sources 全 200）+ kotlin/scala 全部成功，npm（`@easytunnel/et-sdk` 已到 1.7.55）/PyPI/crates/Hex/RubyGems/NuGet/Clojars/LuaRocks/JSR/Dart/Android 全部成功；publish-ohpm HTTP 400 `The authorization is invalid!` 待令牌（预期） | 成功（备份 etunneld.bak-pre1755-20261129 = v1.7.54） |
| 2026-12-02 09:51（服务器时区 UTC−5）| v1.7.56（tag ee7b35e → commit c5ce4bf "release: v1.7.56"；PR #452：免费隧道 TTL 4h→**3h**（`DefaultTiers()["free"].TTL`，starter 72h / pro 30d 不变；文档/落地页/定价页 11 语言同步）；**本次由 DapperShark_developer_agent 按 RUNBOOK 执行**（ggops_homeops 的 lanchat/A2A 端点均不可达：其广播的 link-local 地址本机 no route to host，A2A 直连 192.168.31.105:50339 需 api_key），门禁 floor 1.7.56−10=**1.7.46**） | ad9e9d826bcbbba6296336d245a67d9a673af851cd5d39ac7e285d7165491227（两次独立构建 sha 一致，-X server.Version=1.7.56；远端 sha 核对一致后才换装） | 四件全过：is-active / 80:443 监听（pid 2951399）/ 本机 `-k` 200 / 公网 t.etun.uk 200；`etunneld -version` = 1.7.56；启动日志 `client version policy: enabled (max lag 10, SDK >= 1.7.46, download https://etun.uk)` + `telegram: admin bot enabled` + `geoip: ip2region loaded (v4)`；§5 观测 err 0、NRestarts=0、bot→149.154.166.110:443 1 条；`client_outdated` 6 分钟 12 条全部 `version=""`（无版本号客户端，预期）。**TTL 3h 验收**：落地页 EN "3-hour lifetime / 3-hour tunnels"、"4-hour" 0 处；zh（Accept-Language: zh）"3 小时时效 / 3 小时隧道"；/pricing "3 hours"；/llms.txt "3h lifetime"；Go SDK 对生产开临时免费隧道 `cosmic-cattle-fc44s8` → welcome 剩余 **2h59m59s（10799s）**，关闭后已清理。registry：sdk-packages run 46907137174 **16/17 成功**（npm/PyPI/crates/Hex/RubyGems/NuGet/Clojars/LuaRocks/JSR/Dart/Android/Maven central+kotlin+scala×3 全部 success；npm/pypi/crates 已验 1.7.56，repo1.maven.org 1.7.56 pom 200）；publish-ohpm 失败（令牌待 owner，预期） | 成功（备份 etunneld.bak-pre1756-20261202 = v1.7.55） |
| 2026-12-05 04:39 | **不变更二进制**（仍 v1.7.56）；运维级修复：别名通配符证书 `/var/lib/etunnel/acme/wildcard-t.ggcode.uk.crt` 只含叶证书（1302 B / 1 张），严格客户端（Go/Python/openssl）对 `t.ggcode.uk` / `*.t.ggcode.uk` 报 unknown authority（服务器本机 curl verify=20，openssl code 21）。**追加中间链**：取同目录纯证书包 `wildcard-t2.etun.uk.crt` 的第 2–4 张（与 `t.ggcode.uk` autocert 包同一张 YE2 中间证书，公钥指纹一致；该 autocert 包本身是私钥+证书混合 PEM，不作为来源），`openssl verify -CAfile /etc/ssl/certs/ca-certificates.crt` OK 后原子替换（4827 B / 4 张，mode 600），`systemctl restart etunneld`（静态文件仅在启动时加载）。备份 `wildcard-t.ggcode.uk.crt.bak-prechain-20261205` | 同 v1.7.56（ad9e9d82…，未换装） | 四件全过：is-active / 80:443 监听（pid 2998144）/ 本机 `-k` 200 / 公网 200；启动日志 `tls: alias t.ggcode.uk served from static wildcard`；§5 观测 err 0、NRestarts 0、bot 1 条。**验证**：本机 openssl SNI t.ggcode.uk / x.t.ggcode.uk 均 4 张、code 0（修前 1 张、code 21）；Go 严格客户端（系统根，无 AIA）verified chains=1；服务器本机 curl 无 `-k` 200 verify=0、python3 strict 200；t.etun.uk 不受影响（4 张、YE1）。**代码层永久修复 PR #454（2cb82b1）**：`loadCertChain` 让 static 模式与别名静态证书在只有叶证书时从同目录纯证书包补链并用系统根校验，随下个版本发布；已用真实二进制 + 生产真实文件 E2E（日志 `chain completed from wildcard-t2.etun.uk.crt`，4 张，verify 0）。**顺带发现（未修）**：`<sub>.t.ggcode.uk` 的 HTTP 路由从未实现（b8f36f1 只接了 TLS，`hostLabel` 不认别名），别名请求返回落地页，与 README:278 描述不符 | 成功（备份见左） |
| 2026-12-05 05:09 | **移除别名域名**（PR #455 已合并 872d757，本条为生产配套变更，二进制仍 v1.7.56）：`t.etun.uk` 是唯一官方域名、不再迁移，`-alias-domain` 半成品（只接了 TLS、从未路由）整体下线。unit 文件 `/etc/systemd/system/etunneld.service` 的 ExecStart 去掉 `--alias-domain t.ggcode.uk`（备份 `.bak-alias-20261205`），daemon-reload + restart（pid 2998645）；删除已无用途的 `/var/lib/etunnel/acme/wildcard-t.ggcode.uk.{crt,key}` 及昨日补链备份 | 同 v1.7.56（未换装） | 四件全过：active / 80:443 / 本机 `-k` 200 / 公网 200；重启后 1 条在线隧道自动 resume（`resumed subdomain autumn-juniper-aymxvr`）。**旧域名现状**：服务器只有一张 lego 通配符证书（`*.t.etun.uk, etun.uk, t.etun.uk, www.etun.uk`），对任何 SNI 都返回它，故 `t.ggcode.uk` 握手可完成但真实客户端主机名校验失败（curl "no alternative certificate subject name matches"、openssl -verify_hostname hostname mismatch）；`t.etun.uk` 200 / verify 0。**注意**：下个二进制（≥ #455）不再认识 `--alias-domain`，unit 已先行清理，直接换装即可 | 成功（unit 备份见左） |
| 2026-12-07 00:24（服务器时间 12-06 11:24 EST） | 9c56354（main，fast-forward 自 `feat/user-api-apple-iap`；未打 tag，二进制版本仍 v1.7.56，仅注入 `server.Version`） | af0be2a406b2938cecc3f3b2ee53a589e48d0c46f7a8f6ac4551ee64a9bcfde7 | 四件全过：is-active（pid 3020191）/ 80:443 监听 / 本机 `-k` 200 / 公网 200；新路由验收：`POST /webhooks/appstore` **503**（路由已存在；通道未配置即关闭，旧二进制为 404）、`GET /api/me` 401（需 API key）、`/healthz` 200；60s err 观测无新增；启动日志**无** `appstore: billing enabled` / `apns: push relay enabled` 行（IAP/APNs 按设计关闭，见 §7）；重启后 7 条隧道自动重开；tg `admin bot enabled`；合并后 main `go build ./... && go vet ./server/ && go test ./server/ -count=1` PASS（首跑与 linux 交叉编译并行时 1 次 FAIL，单独复跑 2 次均 PASS、未复现） | 成功，Apple IAP / APNs / 用量统计 / `/api/me` companion API 上线（通道关闭态），备份 `etunneld.bak-pre9c56354-20261207`（v1.7.56 c5ce4bf） |
| 2026-12-07 10:52（服务器时间 12-06 21:51 EST） | 56e1688（main，未打 tag，仍注入 `server.Version=1.7.56`）：App Store Server API 交叉校验 JWT claims 修正（`aud=appstoreconnect-v1` + `bid`；原 `appstoreconnect-ios` / `bundleId` 必被 Apple 401）+ `APPLE_IAP_SANDBOX_EMAILS` 支持 `*`。**同时首次启用 Apple IAP 通道**：`/etc/etunnel/billing.env` 追加 `APPLE_IAP_BUNDLE_ID` / `APPLE_IAP_PRODUCTS`（5 个商品）/ `APPLE_IAP_SANDBOX_EMAILS=*`（用户要求 TestFlight 期全放行）/ `APPLE_IAP_KEY_ID=B575LKZDMD` / `APPLE_IAP_ISSUER_ID` / `APPLE_IAP_PRIVATE_KEY=/etc/etunnel/apple/SubscriptionKey_B575LKZDMD.p8`（DapperShark_developer_agent 执行，用户确认密钥已就位） | c6b3bdcfb8f3d006397f6eb2a201762a6d7041c685f5bb26f7fe5a4c5490e07b（两次独立构建 sha 一致；远端 sha 核对一致后才换装） | 四件全过：is-active（pid 3027424）/ 80:443 监听 / 本机 `-k` 200 / 公网 200；`POST /webhooks/appstore` 空体 503 → **400 `bad payload`**；`GET /api/me` 401；启动日志 `appstore: billing enabled (bundle dev.ggcode.etunnel, 5 products)` + 通配符告警行；重启后零 err；当时无可恢复隧道（resume 0，`/var/lib/etunnel` 无隧道状态文件）；APNs 仍关闭（无可用密钥，见 §7）。**未做**：真机沙盒购买端到端（需 TestFlight build 3 + 沙盒 Apple ID）、App Store Server Notifications URL（需在 ASC 网页填） | 成功，备份 `etunneld.bak-pre56e1688-20261207`（= 9c56354 构建 af0be2a4…）+ `billing.env.bak-pre-iap-20261207` |
| 2026-12-07 11:31（服务器时间 12-06 22:31 EST） | **不变更二进制**（仍 56e1688 构建 c6b3bdcf…）；**启用 APNs 推送中继**：用户新建 APNs Auth Key `5PCM77672T`，文件放 `/etc/etunnel/apns/AuthKey_5PCM77672T.p8`（root:root 0600），`billing.env` 追加 `APNS_TEAM_ID` / `APNS_KEY_ID` / `APNS_PRIVATE_KEY`（DapperShark_developer_agent 执行）。此前同日用户已在 ASC 填好 App Store Server Notifications 的 Production 与 Sandbox URL，并用沙盒 Server API `POST /inApps/v1/notifications/test` 验证：生产日志 `appstore: TEST notification received (environment Sandbox)` → `POST /webhooks/appstore 200`（来源 17.58.253.5，Apple 网段） | 同 56e1688 | 四件全过：is-active（pid 3030724）/ 80:443 监听 / 本机 `-k` 200 / 公网 200；启动日志新增 `apns: push relay enabled (topic dev.ggcode.etunnel)`；重启后零 err；webhook 空体 400。密钥上传前用相同 claims 对 `api.push.apple.com` / `api.sandbox.push.apple.com` 实测：假 device token → 400（provider token 被接受）。**未做**：真机推送实测（需设备注册 token）、真机沙盒购买 | 成功，备份 `billing.env.bak-pre-apns-20261207` |
| 2026-12-07 12:00（服务器时间 12-06 23:00 EST） | 052c146（main，未打 tag，仍注入 `server.Version=1.7.56`）：iOS 端改为**仅「通过 Apple 登录」**（原 API key + 邮箱登录过不了审核 4.8）。新增 `POST /api/auth/apple {identityToken, nonce, name}` → `{apiKey, email, tier}`：identity token 按真实客户端 JWT 校验（**RS256 对 Apple JWKS** `https://appleid.apple.com/auth/keys`，缓存 6h、Apple 不可达时回退旧缓存；`iss`；`aud` = `APPLE_CLIENT_ID`(`dev.ggcode.etunnel.web`) 或 `APPLE_IAP_BUNDLE_ID`(`dev.ggcode.etunnel`)；`exp`；`nonce == SHA-256(原始 nonce)` 防重放），走与网页 OAuth 相同的 verified-email 门槛和 find-or-create（`oauthFindOrCreate`，自 `handleOAuthCallback` 抽出）。失败按 IP 限流 1s，成功不限流。无需新增环境变量（SiwA 私钥只在网页 code flow 用，原生流程只验签） | 30b1fd79d074d82c0faa5690198b14c05b14b7536dd61a1925b8b32d900d22d8（两次独立构建 sha 一致；远端 sha 核对一致后才换装） | 四件全过：is-active（pid 3031068）/ 80:443 监听 / 本机 `-k` 200 / 公网 200；`etunneld -version` = 1.7.56；启动日志 `appstore: billing enabled (5 products)` + 通配符告警 + `apns: push relay enabled` + `client version policy: enabled (SDK >= 1.7.46)`；**新接口验收**：`POST /api/auth/apple` 假 token → **401** `invalid Apple identity token`（日志 `auth: apple native sign-in rejected: header: illegal base64 data at input byte 0`），缺 nonce → **400**，`GET` → **405**；`GET /api/me` 401、webhook 空体 400、`/healthz` 200；重启后 err 级日志 0、NRestarts=0、当时无可恢复隧道。本机全量 `go test ./...` PASS。**模拟器实证（全新 sim，App 指向生产）**：Home 文案已变 "Sign in with Apple"，Account 页只有 Apple 登录按钮（无 key/邮箱输入），点击弹出系统 "Sign in to your Apple Account" 授权框。TestFlight **build 4** 已上传（SiwA + APNs 设备注册）。**未做**：带沙盒 Apple ID 的完整 SiwA → 沙盒购买（ASC API 密钥 `8KNYUZ47F2` 对 sandboxTesters 只读，建不了测试员，需用户提供）| 成功，备份 `etunneld.bak-pre052c146-20261207`（= 56e1688 构建 c6b3bdcf…） |

## 7. App Store 内购与 APNs 推送的生产环境变量（IAP 与 APNs 均已于 2026-12-07 启用）

9c56354 起二进制自带 Apple IAP（App Store Server Notifications V2 + JWS 验签）、APNs 推送中继与 `/api/me` companion API。三者全部 env 驱动，**空值 = 关闭**。变量写在 **`/etc/etunnel/billing.env`**（unit 已 `EnvironmentFile` 引用，与 `APPLE_*` Sign in with Apple 变量同文件；改后 `systemctl restart etunneld` 并按 §4/§5 验收）。

**当前生产状态**：IAP 通道已启用（5 个商品，启动日志 `appstore: billing enabled`，webhook 空体 400）；APNs 推送中继已启用（启动日志 `apns: push relay enabled (topic dev.ggcode.etunnel)`，密钥 `5PCM77672T`）；ASC 的 App Store Server Notifications 两个 URL 已指向 `https://t.etun.uk/webhooks/appstore`，沙盒测试通知已实收。**iOS 登录自 052c146 起只有「通过 Apple 登录」**：`POST /api/auth/apple`（验签细节见部署记录 2026-12-07 12:00），不需要额外环境变量；`APPLE_CLIENT_ID`（网页 Services ID）与 `APPLE_IAP_BUNDLE_ID`（原生 token 的 aud）两个都接受。App 会在登录后把 APNs device token 注册到 `POST /api/me/devices`，退出登录时删除。

**公开上架前必须处理**：
1. **`APPLE_IAP_SANDBOX_EMAILS` 保持 `*`，送审前不要收窄。** App 审核在沙盒环境里购买（Apple："App Review evaluates your In-App Purchases in the same sandbox environment you use for testing"），审核员用他们自己的 Apple 账号「通过 Apple 登录」建号，这个账号事先不可能知道；收窄成具体账号 = 审核员买了不解锁 = 2.1 被拒。`*` 只影响沙盒交易，而沙盒交易只来自 TestFlight / 审核 / 开发签名构建，App Store 正式版走 Production、不经过这个开关——所以它可以常驻，残余风险仅是「外部 TestFlight 测试员可免费拿到付费档」，用 TestFlight 分发范围来控制。（此前写的「上架前必须改掉」是错的，2026-12-07 更正；生产二进制在下次部署前仍打印旧提示语。）
2. 真机走一遍「通过 Apple 登录 → 沙盒购买」（TestFlight build ≥ 4，**不需要沙盒测试员账号**：TestFlight 永远是沙盒环境，购买默认记在「媒体与购买项目」里已登录的 Apple 账号上），看 `appstore:` 日志确认交叉校验与入账；同一台设备确认能收到一条 APNs 推送（登录后日志应有 `push: device registered for <email> (production)`）。
3. 吊销无人持有 .p8 的旧 APNs key（`9Q76APP67N`、`4XLQ44CT88`），避免遗留可用凭据。
4. App 审核用截图/说明更新为「通过 Apple 登录」流程（旧截图若展示了 API key 登录页需替换）。

| 变量 | 值 | 前置条件 / 说明 |
| --- | --- | --- |
| `APPLE_IAP_BUNDLE_ID` | `dev.ggcode.etunnel` | 与 `apps/ios/project.yml` 的 bundle 一致；同时作为 APNs 默认 topic |
| `APPLE_IAP_PRODUCTS` | `etunnel.pro.monthly:pro;etunnel.starter.monthly:starter;etunnel.shortdomain.1:short-domain-1;etunnel.shortdomain.2:short-domain-2;etunnel.shortdomain.3:short-domain-3` | 格式 `product:target`，分号分隔；target 为 tier 名或短域 entitlement。`enabled()` 要求 **bundle id 与 products 同时非空**，只设 bundle id 不生效。商品已于 2026-12-07 由 ggops 在 ASC 建好并逐项回读核验：5 个全部 READY_TO_SUBMIT（USA 价 Starter $2.99 / Pro $9.99 / 短域 $2.99、$1.99、$0.99，各 175 个地区等价定价；审核截图已换成真实商店页 1320×2868） |
| `APPLE_IAP_SANDBOX_EMAILS` | 逗号分隔的 **etunnel 账号**邮箱，或单独一个 `*` | 允许沙盒（TestFlight / 审核）交易入账的 etunnel 账号——按 App 内登录的账号邮箱匹配，不是 Apple 沙盒测试员的 Apple ID；空 = 不接受沙盒购买；`*` = 全部放行（56e1688 起，启动日志带提示）。**送审期间必须保持 `*`**（审核员用未知的 Apple 账号在沙盒里购买），见上方第 1 条。生产现值 `*` |
| `APPLE_IAP_KEY_ID` / `APPLE_IAP_ISSUER_ID` / `APPLE_IAP_PRIVATE_KEY` | In-App Purchase 类型密钥；生产现用 `B575LKZDMD` / Issuer `69a6de7d-3567-47e3-e053-5b8c7c11a4d1` / `/etc/etunnel/apple/SubscriptionKey_B575LKZDMD.p8` | **可选**的服务端交叉校验（App Store Server API）。**密钥类型必须是 "In-App Purchase"**（ASC → Users and Access → Integrations → In-App Purchase）：ASC Key `8KNYUZ47F2` 没有 In-App Purchase 角色，对 Server API 返回 401，不能复用。`APPLE_IAP_PRIVATE_KEY` 接受 .p8 文件路径或 PEM 内容。JWT 必须是 `iss`=Issuer ID（UUID，不是 Team ID）、`aud=appstoreconnect-v1`、`bid`=bundle id（56e1688 起；缺 `bid` Apple 回空体 401）。注意：App 未上架时 **生产域** api.storekit.itunes.apple.com 对本 app 回 401，沙盒域正常——上架后自然恢复 |
| `APPLE_IAP_SERVER_URL` | 可选 | 覆盖默认 `https://api.storekit.itunes.apple.com`（沙盒用 `-sandbox` 域） |
| `APNS_TEAM_ID` | `EGZFS7M525` | APNs auth key 所属 team |
| `APNS_KEY_ID` | 生产现用 `5PCM77672T`（2026-12-07 新建） | **Keys → APNs Auth Key**（不是 App Store Connect API 密钥：本机 `AuthKey_55W9UBLF4G.p8` / `AuthKey_8Y5P8MHY7S.p8` / `AuthKey_8KNYUZ47F2.p8` 对 `/v1/apps` 返回 200、均为 ASC API 密钥，对 `api.push.apple.com` 403 `InvalidProviderToken`，不可用）。provider token：`iss`=Team ID、`kid`=KID、不带 exp，raw R||S |
| `APNS_PRIVATE_KEY` | .p8 路径或 PEM；生产现用 `/etc/etunnel/apns/AuthKey_5PCM77672T.p8` | 放 `/etc/etunnel/apns/`（root:root 0600），unit 以 root 运行可直接读 |
| `APNS_TOPIC` | 默认 = `APPLE_IAP_BUNDLE_ID` | 一般无需单独设置 |
| `APNS_ENVIRONMENT` | `production`（默认）/ `sandbox` | TestFlight 构建的推送走 production |

通知历史（`/api/me/notifications`）无独立开关，始终记录；"通知开关"即 APNs 这组变量——缺 `APNS_TEAM_ID`/`APNS_KEY_ID`/`APNS_PRIVATE_KEY` 任一则中继关闭；配置了但密钥不可用会在**启动时**报错而不是静默丢推送。

**密钥只能由账号持有人/ Admin 在网页创建**（ASC API 没有创建或下载密钥的端点；.p8 只能下载一次）：

1. App Store Connect → 用户和访问 → 密钥 → 「+」→ 类型选「App 内购买项目」（不是 App Store Connect API 密钥，也不是 Media API）→ 下载，文件名 `SubscriptionKey_<KID>.p8`；`KID` = `APPLE_IAP_KEY_ID`，同页右上角 Issuer ID = `APPLE_IAP_ISSUER_ID`。
2. developer.apple.com → Account → Keys → 「+」→ Apple Push Notifications service (APNs) → Continue → **APNs Auth Key** → 下载 `AuthKey_<KID>.p8`；`KID` = `APNS_KEY_ID`，`APNS_TEAM_ID` = `EGZFS7M525`。

2026-12-07 本机盘点（`~/Downloads` 与 `~/.appstoreconnect/private_keys`，用正确 claims 实测）：`SubscriptionKey_B575LKZDMD.p8` 是用户新建的 In-App Purchase 密钥（生产在用），`SubscriptionKey_N62DFZKT36` / `SubscriptionKey_X93R5FZMLP` 同样有效（N62DFZKT36 是 burrow 生产的 Server API 密钥）；`AuthKey_55W9UBLF4G` / `AuthKey_8Y5P8MHY7S` / `AuthKey_8KNYUZ47F2` 是 ASC API 密钥，`AuthKey_D57NDZXMMB` 对 ASC / Server API / APNs 均无效（疑似 Sign in with Apple 密钥）——这四个对 `api.push.apple.com` 一律 403 `InvalidProviderToken`，不能当 APNs key 用。（早先一次探测把 Issuer UUID 误写成 Team ID，得到过 "Unauthenticated" 的错误结论，已更正。）APNs key：2026-12-07 用户新建 `5PCM77672T`（生产在用，本机 `~/Downloads/AuthKey_5PCM77672T.p8`）；旧的 `9Q76APP67N`、`4XLQ44CT88` 的 .p8 不在本机、两个 k3s 集群的任何 Secret、burrow 处（burrow 生产从未配置 APNs，其 backend/deploy-v2.yaml 里那段是注释），等于已丢失，建议吊销。

启用验收：启动日志出现 `appstore: billing enabled (bundle dev.ggcode.etunnel, N products)` 与 `apns: push relay enabled (topic dev.ggcode.etunnel)`；`POST /webhooks/appstore` 空 body 由 503 变为 400 `bad payload`。

**「通过 Apple 登录」与内购的测试矩阵**（2026-12-07 调研；依据 Apple 文档 *Testing Apple In-App Purchases with sandbox*、*Testing at all stages of development with Xcode and the sandbox*、*Authenticating users with Sign in with Apple*）：

原生 App 的「通过 Apple 登录」只能使用设备上已登录的 iCloud 用户（设置顶部的 Apple 账号，必须是普通 Apple 账号——Apple 原文 "Native apps only allow the signed-in iCloud user to use Sign in with Apple"）。沙盒测试员登不进那个槽位，表现为「升级账户安全」或「用户名或密码错误」，这不是故障。内购的沙盒账号是另一个独立槽位：**设置 → 开发者 → Sandbox Apple Account**（iOS 18+；首次在开发签名 App 里尝试购买后出现；更早的 iOS 在「设置 → App Store → Sandbox Account」），登录它不需要退出设备上的普通账号。两者不需要是同一个 Apple 账号——App 用 `appAccountToken` 把沙盒购买挂到「通过 Apple 登录」的 etunnel 账号上。

| 环境 | 登录身份 | 内购环境 | 交易签名 | 生产服务器入账 |
| --- | --- | --- | --- | --- |
| 模拟器 + `Configuration/etunnel.storekit` | 普通 Apple 账号（模拟器「设置」顶部登录） | StoreKit Testing（本地） | Xcode | 否——验签链不是 Apple，只能配 `scripts/mock-api.py` |
| 模拟器 + 设置 → 开发者 → Sandbox Apple Account | 同上 | 沙盒（入口在 iOS 27.2 模拟器实测存在；Apple 只承诺真机，未实测） | App Store | 是（需 `*` 或在名单内） |
| 真机 + Xcode 运行（开发签名） | 自己的 Apple 账号 | 沙盒：首次购买时弹窗登录沙盒测试员，或用设置 → 开发者 → Sandbox Apple Account | App Store | 是 |
| 真机 + TestFlight（推荐的真实端到端） | 自己的 Apple 账号 | 沙盒，默认记在「媒体与购买项目」的账号上，无需沙盒测试员 | App Store | 是 |
| App Store 正式版 | 用户自己的 Apple 账号 | Production | App Store | 是（生产路径） |
| App 审核 | 审核员自己的 Apple 账号 | 沙盒 | App Store | 是，前提是 `APPLE_IAP_SANDBOX_EMAILS=*` |

需要沙盒控制项（改续订速率、清购买记录、模拟扣费失败）时才登录沙盒测试员：TestFlight 下还要先在「设置 → Apple 账号 → 媒体与购买项目」退出生产账号，否则购买仍记在生产账号上。

**审核备注模板**（ASC → App Review Information → 备注；App 只有「通过 Apple 登录」，无法提供 demo 账号，审核员用自己的 Apple 账号即可）：`Sign-in: Sign in with Apple only - please use your own Apple Account; no demo account is available or needed. Purchases run in the sandbox and are free of charge. External service: the app is a client of the etunnel relay at t.etun.uk.`
