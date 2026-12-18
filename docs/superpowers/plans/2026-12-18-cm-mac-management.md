# CM 一键管理 AWS Mac 实施计划

**目标**　让操作人员通过 Apple 账号管理固定公网 IP 对应的 AWS Mac。新建实例使用每日同步的官方镜像目录，并阻止同一 EIP 的重复主机分配。

**架构**　CM 服务端每天把 AWS 镜像、机型兼容性和价格发布为数据库快照。网页、CLI 和 MCP 共用现有 AWS 决策与创建服务。服务端按 AWS 账号、Region、EIP allocation ID 串行处理会改变主机状态的任务。

**技术栈**　Go、AWS SDK for Go v2、现有 MySQL 仓储、现有 CM 管理页和任务机制。

**实现基线**　`39fa958`。分五阶段交付，每阶段独立提交。AWS 资源操作继续遵循 ConnectMac 的预览与确认规则。

## 1. 明确固定绑定与资源状态

现有 Profile 持有 Apple 邮箱、AWS profile、Region、EIP allocation ID、可用区和子网等运行配置。继续使用现有配置继承和 Profile 管理。AWS profile 名用于加载凭据，资源唯一性使用实际 AWS 账号 ID。

- [ ] 在 `internal/connectmac/config.go` 和现有校验逻辑中保留旧配置读取规则。保存或启用托管 Profile 时，验证同一 AWS 账号和 Region 下的 EIP allocation 只绑定一个 Apple 账号。使用绑定账号与 Region 查询 EIP，并核对子网所在的可用区。历史重复绑定列出冲突并阻止创建。
- [ ] 在 `internal/connectmac/aws_status.go` 和 `internal/connectmac/web_aws_lifecycle.go` 复用现有托管资源发现。将决策统一为已就绪、等待就绪、复用可用空主机、允许新建或阻塞。过渡状态、未知归属、多个主机或查询失败均阻塞新建。
- [ ] 显式区分 EIP 的「当前未关联」与主机「已释放」。前者在实例终止后可能立即出现，不能据此清除占用。
- [ ] 用现有 AWS 假客户端验证已有实例、空主机、pending、清理中、发现失败和配置冲突。只有无活动主机、无活动实例且无未完成创建任务的绑定可以进入新建。

## 2. 每日刷新 AWS Mac 目录

- [ ] 新增 `internal/connectmac/aws_mac_catalog.go`，通过现有 AWS 客户端组织只读同步。用 AWS 公共 SSM 参数发现官方 macOS 镜像，再通过 EC2 镜像元数据核对 AWS 所有者、Region、架构、可用状态及弃用时间。记录 macOS 系统版本；AMI 构建日期只用于同版本排序，无法识别版本的条目不参与自动选择。
- [ ] 复用 `internal/connectmac/aws_capacity.go` 的机型和可用区查询。镜像兼容性使用 AWS 支持信息与 CM 可维护的最低系统版本映射，不能只匹配架构。对照 AWS Dedicated Host 按需报价核对 Region、机型、计费单位和币种，保存原价及采集时间。未知兼容性或未知价格的条目显示原因，不作为自动选择候选。
- [ ] 在 `internal/connectmac/member_store_mysql.go` 的现有迁移和仓储模式上增加刷新批次及候选数据。批次记录 AWS 账号、Region、业务日期、开始与完成时间、状态和错误。候选以批次、AZ、机型、AMI 去重，记录架构、系统版本、价格及来源。事务内写入完整数据并切换当前批次，区域失败时保留该区域的上一次成功批次。
- [ ] 在 `internal/connectmac/app_web.go` 接入现有服务端生命周期。按 `Asia/Shanghai` 每天 00:00 刷新；服务启动时补跑当天尚未成功且没有其他任务正在运行的批次。使用数据库唯一键和任务占用避免多进程重复刷新。开机流程只读已发布批次，不查询整个 AWS 镜像列表。
- [ ] 增加管理员的只读目录页，展示账号、Region、架构、机型、macOS 版本、AMI、报价、兼容性、更新时间和刷新结果。普通成员只在授权 Profile 的预览中看到所选镜像。首版沿用当前部署的管理页入口，沿用现有角色校验。
- [ ] 验证并发刷新、跨零点、单区域失败、重复数据、重启补跑及无成功快照。旧快照继续可见且标记过期，自动创建默认在超过 48 小时或无快照时阻塞。48 小时是可配置的初始建议。

## 3. 统一机型与 AMI 选择及预览

- [ ] 扩展 `internal/connectmac/aws_types.go` 和 `internal/connectmac/aws_create.go`。新建先按绑定 Region、配置的可用区和子网、机型与镜像兼容性、账户主机配额等条件过滤。按 **ARM 优先、macOS 系统版本按数字降序、同版本主机小时价升序** 排序。价格相同再使用既有机型优先级和稳定键排序。只有 Profile 已启用 Intel 回退时才考虑 Intel。
- [ ] 复用已有的 available 空主机时锁定该主机的机型和 Region，只选择该机型兼容的最高系统版本。已有实例按原就绪流程处理。主机容量以当前 AWS 状态与分配结果为准，目录中的区域上架信息仅用于候选过滤。
- [ ] 为 Profile 增加显式的目录模式，默认沿用固定 AMI。旧 CLI 在收到目录模式的 Profile 时不得静默用旧 AMI 启动。由服务端为新版网页、CLI 和 MCP 返回决策与预览结果；无服务端目录访问能力时明确报错。原有离线固定 AMI 模式保留。
- [ ] 在 `internal/connectmac/aws_format.go`、`app_aws.go`、`mcp_aws.go` 及网页技术预览显示 EIP、Region、AZ、决策、机型、macOS 版本、AMI ID、价格和目录时间。确认关联一个有期限的预览，绑定操作者、Profile 修订号、EIP、Region、机型和 AMI。跨零点仍使用已展示并验证可用的 AMI。预览过期、配置变化或确需换机型或镜像时重新预览。
- [ ] 验证新版高价 ARM 优先于旧版低价 ARM、同版本低价优先、`26.10` 高于 `26.9`、Intel 开关、跨 Region 隔离、兼容性排除及三种入口的 AMI 一致性。

## 4. 按 EIP 串行执行与恢复

- [ ] 在现有 MySQL 任务仓储增加以 AWS 账号、Region、EIP allocation ID 为键的持久占用记录。记录 Apple 账号、任务、主机 ID、状态和更新时间。打开、创建、在已有主机启动、显式释放和自动释放通过同一占用规则协调；目录模式的资源写操作统一走服务端执行器。
- [ ] 确认后先取得占用，再重新查 AWS 主机与实例。分配 AWS 主机前写入操作意图及可追踪的幂等标识；分配成功后立即记录主机 ID。如果 AWS 返回结果不明确、进程中断或持久化失败，下次执行先对账，结果未知期间阻塞分配。超时仅触发对账，不能清除主机占用。
- [ ] 在 `internal/connectmac/aws_create.go` 中，已分配 Host 后发生 EC2 启动失败，记录原始错误并停止当前任务。保留原主机供显式恢复。仅 available 主机可启动实例。继续沿用现有 AWS readiness 检查，checks 通过后再允许连接。
- [ ] 在 `internal/connectmac/aws_destroy.go` 和 `auto_release.go` 中保留现有释放语义：必要时解除关联，终止受管 EC2，当次执行延期释放 Host；后续在 AWS 允许时释放 Host，确认已释放后才解除占用。全程保留 EIP allocation。
- [ ] 验证两位管理员同时确认只触发一次 AllocateHost、打开与释放并发、AWS 请求超时后的恢复、分配成功后写库失败、EC2 启动失败、EIP 已解绑但主机仍存在、已释放后允许再次开机。并发测试同时覆盖进程内和跨进程占用。

## 5. 验收、上线与回滚

- [ ] 执行 `go test ./internal/connectmac`、`go test -race ./internal/connectmac` 和 `go test ./...`。使用现有 MySQL 测试环境验证事务、唯一键和旧数据迁移。AWS 假客户端追踪只读预览不调用 AllocateHost、RunInstances、AssociateAddress 或 ReleaseHosts。
- [ ] 在 staging2 运行一次只读目录刷新，抽查 `cm-user` 的 `us-west-2` 数据。比较管理页、`cm aws plan` 和网页开启预览中的同一机型与 AMI，同时验证无目录、过期、报价缺失、主机占用时的提示。需要实机分配的验收单独做操作预览和审批。
- [ ] 先以只读方式发布目录、影子排序和差异日志，再对一个已核实的 Profile 启用目录模式，随后扩至俄勒冈其他 Profile。上线前盘点 EIP 和活跃或过渡中的主机，把占用记录与 AWS 状态对齐。
- [ ] 记录刷新批次、候选排除原因、预览编号、所选 AMI 和资源操作结果。监控刷新失败、目录过期、预览与确认冲突及未恢复的主机占用。
- [ ] 回滚优先将 Profile 切回此前经过验证的固定 AMI；继续运行 EIP 占用和 AWS 对账。现有实例无需替换。回滚前后分别检查打开预览和释放状态，避免因关闭目录选择而丢失主机占用。

## AWS 参考

- [macOS AMI 公共参数](https://docs.aws.amazon.com/systems-manager/latest/userguide/parameter-store-public-parameters-ami.html)
- [EC2 Mac 实例](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-mac-instances.html)
- [EC2 macOS AMI 发布说明](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/macos-ami-overview.html)

## 目录选型启用方式

服务端和其后台任务运行环境设置 `CONNECTMAC_MAC_CATALOG_SELECTION=1` 后，创建预览使用 MySQL 中带可用区和报价的目录。升级后需要至少一次成功刷新，上一版本的目录没有机型或价格字段。CLI 和 MCP 若启用相同变量，需要访问同一个服务端 MySQL 目录。固定 AMI 配置继续支持原有操作模式。

目录同步账户需要 `pricing:GetProducts`，同时保留现有 EC2 只读查询权限。报价取 AWS Price List 在绑定 Region 的公开按需 Dedicated Host USD 小时价；目录没有可靠报价或版本下限的机型仅供查看。M3 Ultra 和 M4 Max 的版本下限仍待核实。实例机型和 AMI 的支持范围不能替代已分配主机的固件检查。

使用 `cm aws open <profile>` 读取预览，确认时把显示的 token 通过 `--catalog-plan` 传入。网页自动传递 token，MCP 使用 `catalog_plan` 字段。重新核对发现所选机型、AMI、价格或资源状态变化时，停止并重新预览。目录模式下本次只尝试已确认的第一候选。

## EIP 占用锁实施与验证

MySQL 服务启动时创建 `cm_aws_eip_occupancy`。网页、后台任务、CLI 和 MCP 使用同一 MySQL 时，以 STS 返回的 AWS 账号、Region、EIP allocation ID 为键。MySQL 会话锁协调同时运行的进程，持久占用记录独立于会话锁。

创建在请求 AllocateHosts 前记录幂等 token，并在 AWS 主机上标记该 token 和 EIP allocation ID。收到主机 ID 后写回占用。如果调用超时、进程中断或回写失败，后续请求依据 AWS 标签找回该主机；查不到明确结果时继续阻塞创建，无自动过期。复用要求现有主机属于同一个 Profile 且可用、为空。终止 EC2 的释放操作保留占用，后续运行确认 Dedicated Host 进入已释放状态后才能清除。EIP allocation 始终保留。

旧主机通过现有托管标签发现。旧主机缺少 EIP 标签时，同一 Apple 账号在同一 Region 下归属不明的活动主机会阻塞分配；上线前应对照历史 Profile、EIP 与主机，确认旧绑定。远程 Profile 的变更须走具备共享 MySQL 的 CM 服务。旧版客户端、独立本地 Profile 和直接调用 AWS 的进程不参加这把锁；生产写权限应集中到受控 CM 服务。

本地隔离 MySQL 验证可运行 `CM_TEST_OCCUPANCY_MYSQL_DSN=... go test ./internal/connectmac -run '^TestMySQLAWSEIPCrossProcess$' -v`。该测试运行两个进程，验证同一键互斥、不同 Region 独立、进程释放锁后占用仍保留。staging2 上线前只读检查现有软件版本及 Profile 状态；本次不部署或执行 AWS 创建、释放。
