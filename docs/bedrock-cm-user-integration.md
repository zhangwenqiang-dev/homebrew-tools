# cm-user 的 Amazon Bedrock 接入与排查

更新日期：2026-11-04（北京时间）。用于个人开发测试及账号访问排查。本文不包含密钥正文。

当前状态：用户随后要求删除密钥，凭据 `ACCA5QDJ7KE4HJNU27A3Q` 已从 AWS 删除，查询列表为空；本机 `/Users/wenqiang/.aws/bedrock-cm-user.json` 也已删除。IAM 用户 `cm-bedrock-api` 及其受限策略暂留。下文的创建、保留、到期信息为历史记录，示例需要未来重新创建凭据后才能运行；旧 key 无法恢复使用。

## 1. 已阅读的 AWS 官方文档

- [Bedrock API keys：类型、有效期与区域](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys.html)
- [生成 API key](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys-generate.html)
- [使用 API key：Bearer header 与环境变量](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys-use.html)
- [IAM 返回字段 ServiceSpecificCredential](https://docs.aws.amazon.com/IAM/latest/APIReference/API_ServiceSpecificCredential.html)
- [API key 生成与使用权限](https://docs.aws.amazon.com/bedrock/latest/userguide/api-keys-permissions.html)
- [Converse API](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_Converse.html)

AWS 将长期 API key 定位于探索测试；生产环境优先使用 IAM 角色、临时凭据或短期 token。短期 token 最长 12 小时，本次创建的是有效期 30 天的服务专用凭据。

## 2. 接入需要哪些信息

| 信息 | 本次配置 | 用途 |
|---|---|---|
| AWS 账号 ID | `927935189304` | 账单与资源所属账号 |
| 管理用本地 profile | `cm-user` | 创建、查询、禁用或撤销密钥；普通 Bearer 调用不需要它 |
| 密钥所属 IAM 用户 | `cm-bedrock-api` | 独立受限身份，不继承 cm-user 的管理员权限 |
| 区域 | `us-west-2` | 必须与客户端和端点配置一致 |
| 模型基础 ID | `amazon.nova-micro-v1:0` | Nova Micro 模型名称 |
| 实际调用 ID | `us.amazon.nova-micro-v1:0` | 美国跨区域推理配置；请求可能路由至其他美国区域 |
| Runtime 基础端点 | `https://bedrock-runtime.us-west-2.amazonaws.com` | 模型推理端点 |
| HTTP 路径 | `/model/us.amazon.nova-micro-v1%3A0/converse` | Converse 请求路径 |
| HTTP 方法 | `POST` | 发送 JSON 消息 |
| 认证 | `Authorization: Bearer <API_KEY>` | 将密钥放在请求头 |
| 内容类型 | `Content-Type: application/json` | 请求体编码 |
| 环境变量 | `AWS_BEARER_TOKEN_BEDROCK` | 官方 SDK 支持的 token 变量 |
| 最小测试输出限制 | `maxTokens: 8` | 控制费用及 token 配额预留 |
| 密钥本机保存位置 | `/Users/wenqiang/.aws/bedrock-cm-user.json` | 私密文件，权限 600，文档和 Git 不保存密钥 |
| 凭据管理 ID | `ACCA5QDJ7KE4HJNU27A3Q` | 查询、停用及删除凭据；它不是 API key |
| 到期时间 | `2026-12-04 17:39:28 +08:00` | AWS 自动到期，不代表永久有效 |

使用 Bearer key 时不需要把 AWS Access Key ID、Secret Access Key 或 cm-user 的凭据交给应用。客户端仅需密钥、区域、模型 ID、端点及请求内容。

## 3. 创建和保存方式

创建独立 IAM 用户 `cm-bedrock-api`，添加内联策略 `NovaMicroOnly`，调用 `iam create-service-specific-credential`，服务名为 `bedrock.amazonaws.com`、有效期 30 天。密钥仅保存在上述 600 权限 JSON 文件，不输出到聊天、命令日志或文档。

本次文件包含 `account`、`region`、`user`、`model`、`credentialId`、`created`、`expires`、`apiKey` 和 `rawCredential`。其中 `apiKey` 和 `rawCredential` 中的 secret 均为敏感内容，分享文件相当于分享密钥。

官方文档有不同版本的字段描述：Bedrock 示例使用 `ServiceApiKeyValue`；IAM/CLI 实际可能返回 `ServiceCredentialSecret`，或 `ServicePassword`。本次原样使用服务返回的密钥字段，不把 alias 和 secret 自行拼接、编码。`ServiceCredentialAlias` 是公开标识，不能单独用作 token。之前的拼接编码测试不应作为原始 key 有效性的判断依据。

## 4. 当前权限范围

内联策略 `NovaMicroOnly`：

- `bedrock:CallWithBearerToken`：Resource 为 `*`，并限定请求区域为 `us-west-2`。
- `bedrock:InvokeModel`：仅允许本账号的 `us.amazon.nova-micro-v1:0` inference profile，及 `us-east-1`、`us-east-2`、`us-west-2` 的 Nova Micro foundation model ARN。
- 没有 EC2、IAM 管理、账单写入或其他模型权限；未创建普通 AWS access key 或控制台密码。

该 key 当前针对 Bedrock Runtime 的非流式 Converse 测试。切换其他模型、流式接口、Mantle/OpenAI 兼容端点时，需要分别核对模型支持与 IAM 权限，不能直接假定通用。

## 5. 最小可复现测试

下面 Python 示例仅用标准库，通过 HTTPS Bearer token 调用，不读取 cm-user 的普通 AWS 密钥。读取实际密钥后不打印它。

```python
import json
from pathlib import Path
from urllib.request import Request, urlopen
from urllib.error import HTTPError

config = json.loads(Path('/Users/wenqiang/.aws/bedrock-cm-user.json').read_text())
url = ('https://bedrock-runtime.' + config['region']
       + '.amazonaws.com/model/us.amazon.nova-micro-v1%3A0/converse')
body = json.dumps({
    'messages': [{'role': 'user', 'content': [{'text': 'Reply only: OK'}]}],
    'inferenceConfig': {'maxTokens': 8, 'temperature': 0}
}).encode()
req = Request(url, data=body, method='POST', headers={
    'Authorization': 'Bearer ' + config['apiKey'],
    'Content-Type': 'application/json'
})
try:
    with urlopen(req, timeout=30) as response:
        print('HTTP', response.status)
        print(response.read().decode())
except HTTPError as error:
    print('HTTP', error.code)
    print('Request ID:', error.headers.get('x-amzn-requestid'))
    print(error.read().decode())
```

运行示例前将代码保存为自己的测试脚本。每次调用仍可能计费；本次输出上限仅 8 token。不要将密钥硬编码到网页、App 客户端或代码仓库。

对照测试使用 AWS SigV4：

```bash
aws bedrock-runtime converse --profile cm-user --region us-west-2 \
  --model-id us.amazon.nova-micro-v1:0 \
  --messages '[{"role":"user","content":[{"text":"Reply only: OK"}]}]' \
  --inference-config '{"maxTokens":8,"temperature":0}'
```

若 shell 已设置 `AWS_BEARER_TOKEN_BEDROCK`，对照测试前先在该测试进程中移除此变量，以保证验证的确实是 SigV4 身份。

## 6. 测试和排查记录

本次创建并保留密钥后的最小调用结果：

| 项目 | 结果 |
|---|---|
| HTTP 状态 | `400` |
| Request ID | `ebec34e9-71d3-4b67-a3ce-853bd5211416` |
| 响应 | 要求补充资料验证 corporate customer 资格并申请 Bedrock allowlisting |
| 模型输出 | 没有生成结果，未返回 token usage |
| 资源处理 | IAM 用户、内联策略、API key 和本机私密文件全部保留，失败后没有删除 |

原样使用密钥后，本次不再返回 Authentication failed，而是与此前 cm-user SigV4 调用一致的账号准入提示。这支持当前请求已越过密钥格式认证环节；在准入通过并成功推理前，不能断言所有模型权限与调用链路已验证完毕。上一次把 alias 与 secret 拼接编码是错误处理，不应沿用。

账号准入错误不能靠新增 IAM Allow 或提高 RPM/TPM 解决，也不能推广为“所有个人账号均禁止使用”。

申请入口：[Bedrock 访问审核工单](https://support.console.aws.amazon.com/support/home#/case/create?issueType=customer-service&serviceCode=account-management&categoryCode=bedrock-allowlisting&locale=en)。如实填写个人开发者或公司身份、账号、区域、模型和用途，向 AWS 确认准入条件。

排查顺序：

1. 检查凭据状态、到期时间、区域和密钥字段是否原样使用。
2. 新建 IAM 策略存在传播延迟；等待后再作一次小请求，不重复创建 key。
3. HTTP 403 认证失败：检查 token 与区域，不把它直接当作配额不足。
4. AccessDenied：检查 Bearer 使用权限、模型 ARN、跨区域目的地、SCP 等限制。
5. 要求 corporate customer 验证的 ValidationException：走账号审核工单。
6. ThrottlingException：检查 maxTokens、请求/分钟、token/分钟及限流指标。
7. 成功标准：HTTP 200、返回模型消息与 usage；仅创建 Active key 不等于推理可用。

此前查询的 Nova Micro us-west-2 跨区域配额：4,000 请求/分钟、800 万 token/分钟；对最小测试足够。配额与账号准入是不同检查项。

## 7. 查询和手动撤销

以下查询不返回密钥正文：

```bash
aws iam list-service-specific-credentials --profile cm-user \
  --user-name cm-bedrock-api --service-name bedrock.amazonaws.com
aws iam get-user-policy --profile cm-user \
  --user-name cm-bedrock-api --policy-name NovaMicroOnly
```

以下是未来确认不再需要后才手动执行的撤销命令，本次没有执行：

```bash
aws iam delete-service-specific-credential --profile cm-user \
  --user-name cm-bedrock-api \
  --service-specific-credential-id ACCA5QDJ7KE4HJNU27A3Q
aws iam delete-user-policy --profile cm-user \
  --user-name cm-bedrock-api --policy-name NovaMicroOnly
aws iam delete-user --profile cm-user --user-name cm-bedrock-api
```

撤销后保存在本机的旧 key 同样失效。密钥值只能在创建/重置时获取，后续 list 操作不能重新取回；到期后需要明确执行轮换并更新私密文件，不能用重复执行创建脚本代替。
