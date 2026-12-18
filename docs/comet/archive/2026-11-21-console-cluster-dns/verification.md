---
generated_from_state_version: 21
---

# Verification

## Current result

- Result: **Verification passed; your confirmation is required**
- Verification status: **Acceptance reviewed in the implementation session**
- Goal cycle: 1
- Iteration: 3
- Verifier attempt: 1
- Completed: 2026-11-21T13:29:19.967Z
- Summary: 6/6 acceptance passed. Added and ran repository regression tests for normal uninstall completion and historical UID callbacks. Prior real OCI matrix retained for the unchanged production candidate.

## Acceptance

| ID | Result | Source | Criterion | Reason |
| --- | --- | --- | --- | --- |
| A1 | passed | brief.md | A1。具备 DNS 查看权限的账号从 Console 找到列表与详情，可看到真实域、记录和目标。具备管理权限的账号可新增、更新和删除；查看者和无权限身份的直接写请求被拒。 | Real Console created and bound DNS and displayed real receipts. Real API list, detail and watch enforce target scope. Unauthorized record writes and ordinary DNS administrator manual cleanup return 403. Cypress verb-specific roles passed. |
| A2 | passed | brief.md | A2。域和记录按新请求格式写入。根记录及精确 A/AAAA 可创建并查询，非法主机名、地址族、受保留域和重复数据得到字段错误。修改说明、目标和单条记录时保留无关记录。创建域的请求无法夹带记录或同步目标，陈旧写入返回 409。 | Go contracts cover strict create, relative/root A/AAAA records, field validation and preservation. Real API returned 409 and preserved both current target UIDs. A new same-name domain rejected the old resourceVersion. |
| A3 | passed | brief.md | A3。未选目标时保存数据不触发 CoreDNS 写入。选中 A、B 后同步正确记录；未选集群、原 Kubernetes Service 解析、未命中的上游解析和手工配置保持正常。 | No target changed either ConfigMap. A and B are isolated. Manual RRsets, Kubernetes Service and unmanaged negative responses were preserved. ClusterFirst reached the real NodeLocal cache in forwarding and bypass modes. Bypass refused a write and kept the exact Corefile and version. |
| A4 | passed | brief.md | A4。B 不可用期间 A 可独立完成下发，B 展示错误并在恢复后追上最新配置；重复协调结果一致，旧一轮结果不能把新一轮显示为已下发。 | Live B outage leaves A able to apply. B resumes latest generation after Server restart. Wrong successful Kubernetes write and missing write plus readback do not falsely advance the receipt. A second platform UID cannot own the same real ConfigMap. Periodic reconciliation repaired edits and erased blocks while preserving unrelated bytes and no-change versions. |
| A5 | passed | brief.md | A5。从选中集群 Pod 分别验证 A、AAAA、更新和删除。解绑或删除域时仅回收该域受管配置，保留另一域和手工配置；遇到管理块冲突或不支持的 CoreDNS 布局时保留已有配置并提供原因。 | Final candidate bound DELETE returns 202 and completes after cleanup on both clusters. Every Ready CoreDNS replica and default Pod recovered manual A/AAAA/TXT while preserving another domain. Actual timeout, service reroute, absent original ConfigMap, manual zone and ambiguous markers preserve the required ownership and cleanup behavior. |
| A6 | passed | brief.md | A6。首版启动时使用全新 DNS 存储，Corefile 有同名手工区或归属不明内容时保留配置并明确报错。验证可撤回本次受管片段，普通 Service 和手工 DNS 仍可用。Go 测后端契约与收敛，Cypress 测界面和权限，保留 `sh-dev` 实际解析与恢复的证据。 | Earlier exact-candidate forced deletion/same-name UID, unknown markers and local rollback passed. The genuine OCI Agent normal-uninstall matrix also passed for management enabled, disabled and sync paused: 3 Succeeded operations, zero A API requests during completion, and only old A targets removed. Historical callbacks for all 3 were replayed against distinct same-name UIDs and generated zero A CoreDNS requests. DNS records and B applied revision 2 and ConfigMap were retained. Added and passed three Go regression subtests on sh-dev for normal completion, already-absent cluster and historical same-name replacement. The test asserts zero target API requests, unchanged domain and A/AAAA records, and unchanged surviving DNS receipts. |

## Checks

| Agent-reported check | Result | Execution and evidence |
| --- | --- | --- |
| A6 DeleteCluster completion regression | passed | sh-dev Linux amd64, Go 1.24.2. go test -p 2 -count=1 -v ./pkg/controller/operationv2 -run TestBusinessReconcileDeleteClusterForgetsOnlyDestroyedDNSTarget; all three subtests passed. See output/console-cluster-dns-a6-20261121/go-regression.log. |
| Backend DNS and operation controller suites | passed | sh-dev: go test -p 2 -count=1 ./pkg/controller/operationv2 ./pkg/controller/dnscontroller ./pkg/apis/core/v1 ./pkg/server; all four passed. |
| Git diff whitespace | passed | git diff --check passed in the candidate worktree. |
| Reuse prior live DNS acceptance | passed | Compared production Go inputs on sh-dev against the live-tested snapshot; cmd, pkg excluding tests, go.mod and go.sum match. Console unchanged in this iteration. Prior real Console, CoreDNS and A6 three-mode checks are retained; see output/console-cluster-dns-20261121 and output/console-cluster-dns-a6-20261121. |

### Builder-reported evidence

These are Builder reports, not Runtime check receipts or independent verification results.

- A6 DeleteCluster completion regression: passed — sh-dev Linux amd64, Go 1.24.2. go test -p 2 -count=1 -v ./pkg/controller/operationv2 -run TestBusinessReconcileDeleteClusterForgetsOnlyDestroyedDNSTarget; all three subtests passed. See output/console-cluster-dns-a6-20261121/go-regression.log.
- Backend DNS and operation controller suites: passed — sh-dev: go test -p 2 -count=1 ./pkg/controller/operationv2 ./pkg/controller/dnscontroller ./pkg/apis/core/v1 ./pkg/server; all four passed.
- Git diff whitespace: passed — git diff --check passed in the candidate worktree.

## Blockers

- **user**: Verification passed; user acceptance is required before Archive. — next: `await-user`

## Risks and skipped work

_None reported._

## Previous iterations

| Goal cycle | Iteration | Attempt | Outcome | Unresolved | Summary | Completed |
| ---: | ---: | ---: | --- | --- | --- | --- |
| 1 | 1 | 1 | blocked | A1, A3, A4, A5, A6 | Code and available checks were reviewed against the approved OCI-based design. A2 passed. A1 and A3 through A6 remain blocked on the missing isolated Kubernetes and live candidate integration environment. | 2026-11-21T08:31:45.810Z |
| 1 | 1 | 1 | recovery | — | 用户明确继续验收，授权使用 sh-dev-2、sh-dev-3、sh-dev-4 创建隔离测试集群，沿用当前候选。 | 2026-11-21T08:34:52.205Z |
| 1 | 1 | 2 | fail | A3, A5, A6 | Live verification found reproducible deletion failure after passing normal production Console and DNS reconciliation checks. | 2026-11-21T09:07:37.922Z |
| 1 | 2 | 1 | blocked | A6 | Five acceptance items validated with the final Server and real Kubernetes DNS planes on sh-dev-2, sh-dev-3 and sh-dev-4. The live delete panic was repaired and regressed. The remaining OCI uninstall matrix requires a separately provisioned KubeClipper-managed fixture. | 2026-11-21T09:26:06.062Z |
| 1 | 2 | 1 | recovery | — | User explicitly requested the remaining A6 real OCI uninstall matrix. Prepare the authorized sh-dev-2, sh-dev-3 and sh-dev-4 fixtures and verify without changing the candidate. | 2026-11-21T12:37:01.573Z |
| 1 | 2 | 2 | pass | — | 6/6 acceptance passed on the OCI-based candidate. The remaining A6 lifecycle matrix and historical callback replay passed on sh-dev-2/3/4. | 2026-11-21T13:18:46.599Z |
| 1 | 2 | 2 | recovery | — | The user rejected the Skill-coordinated Verifier pass. | 2026-11-21T13:25:03.100Z |
| 1 | 3 | 1 | pass | — | 6/6 acceptance passed. Added and ran repository regression tests for normal uninstall completion and historical UID callbacks. Prior real OCI matrix retained for the unchanged production candidate. | 2026-11-21T13:29:19.967Z |



## Conclusion

6/6 acceptance passed. Added and ran repository regression tests for normal uninstall completion and historical UID callbacks. Prior real OCI matrix retained for the unchanged production candidate.
