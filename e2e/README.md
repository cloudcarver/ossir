# OSSIR E2E

这些测试会直接访问真实阿里云 OSS。

默认不会执行。只有设置 `OSSIR_E2E=1` 时才会运行：

```bash
OSSIR_E2E=1 go test ./e2e -v
```

配置来源按优先级依次为：

1. `OSSIR_E2E_*` 环境变量
2. `OSSIR_OSS_*` 环境变量
3. `~/.aliyun/config.json` 里的 `default` profile

可选环境变量：

- `OSSIR_E2E_BUCKET`
  - 指定已存在 bucket。测试会在唯一前缀下读写，并在结束后清理前缀内容。
- `OSSIR_E2E_REGION`
  - 显式指定地域。未设置时尝试从 OSSIR/aliyun 配置推断。
- `OSSIR_E2E_ENDPOINT`
  - 显式指定 endpoint。未设置时默认按 `https://oss-<region>.aliyuncs.com` 生成。

未提供 `OSSIR_E2E_BUCKET` 时，测试会自动创建临时 bucket，并在测试结束后删除。

覆盖场景：

- 真实 multi-platform pull
- 同 key 并发 `forbid-overwrite`
- 同 tag 并发 publish 的 last-writer-wins
- 上传新版本 blob 期间，旧 tag 继续可读
- `tags-index` 失效后显式重建
- 删除 tag 后立即对 pull 生效
- 写时删同一个 tag，最终状态只会收敛到“新版本可读”或“tag 不存在”
- 删时读只会观察到 `200` 或 `404`，不会出现损坏响应
- 中断写产生 orphan blob 后，grace period 保护与 sweep 回收
- 删除产生的 orphan revision/blob 会在 GC 中被清理
