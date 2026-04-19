# OSSIR

OSSIR 是一个基于阿里云对象存储的无服务镜像仓库。提供标准的Pull API，但只能通过OSSIR CLI上传镜像。
提供最便宜的，稳定的，只需要标准Pull API的场景。
详细设计见 [architecture.md](./architecture.md)。

- `ossir` 负责把本地 OCI image layout 发布到 OSS，并提供删除、`tags-index` 刷新、GC。
- `ossir-fc` 部署到阿里云函数计算 FC，提供标准只读 pull API。

## 前提

需要以下工具：

- Go
- 阿里云 CLI `aliyun`
- `jq`
- `python3`: 用于一键部署到阿里云函数计算
- `skopeo`： 将image转为OCI image layout，上传时使用

  ```shell
  sudo apt-get -y install skopeo
  ```

## CLI 用法

需要的环境变量：

- `OSSIR_OSS_ENDPOINT` 建议使用公网 endpoint，因为 blob 下载是 307 跳转到 signed URL。
- `OSSIR_OSS_ACCESS_KEY_ID`
- `OSSIR_OSS_ACCESS_KEY_SECRET`
- `OSSIR_OSS_BLOBS_BUCKET`
- `OSSIR_OSS_META_BUCKET` 留空时，代码里会回退到与 blob 相同的 bucket；部署时建议显式设置。
- `OSSIR_OSS_REGION`


安装 CLI：

```bash
make install-cli
```

如果本地已经 build 好了 Docker image，例如：

```bash
docker build -t demo/app:latest .
```

先把 Docker daemon 里的 image 转成 OCI image layout：

```bash
skopeo copy docker-daemon:demo/app:latest oci:./my-layout:latest
```

然后发布这个 layout：

```bash
ossir push --layout ./my-layout --repo demo/app --tag latest
```

`push` 默认会并行上传所有 blob，并显示类似 Docker push 的逐 blob 进度。进度在终端里会刷新同一个面板，不会持续追加刷屏。默认并发度是 `min(blob 数量, 2 * CPU 核心数)`，可以按网络和 OSS 限流情况调整：

```bash
ossir push --layout ./my-layout --repo demo/app --tag latest --concurrency 8
```

上传遇到瞬时网络/连接错误会持续重试：1s 后第一次重试，之后按 1.5 倍指数退避，最大间隔 15s，直到成功或进程被取消。

如果只想看最终结果，可以关闭进度输出：

```bash
ossir push --layout ./my-layout --repo demo/app --tag latest --quiet
```

如果是新构建镜像，也可以直接用 `docker buildx` 输出 OCI tar，再解包成 layout 目录：

```bash
docker buildx build --platform linux/amd64,linux/arm64 --output type=oci,dest=./my-layout.tar .

mkdir -p ./my-layout
tar -xf ./my-layout.tar -C ./my-layout
```

删除单个 tag：

```bash
ossir delete-tag --repo demo/app --tag latest
```

删除整个仓库下所有 tag 引用：

```bash
ossir delete-repo --repo demo/app
```

重建某个仓库的 `tags-index`：

```bash
ossir refresh-tags-index --repo demo/app
```

tags-index只用于List images API。
因为设计约束，在创建和删除镜像后，List内容不会变化，只有使用了refresh-tags-index才会刷新

执行 GC：

```bash
ossir gc --grace-period 24h
```

上传中断和删除会产生等待回收的文件，需要定期执行gc防止文件数量无线增长

## 部署到阿里云 FC

一键安装 CLI 并部署/更新 FC：

```bash
export OSSIR_OSS_ENDPOINT=https://oss-cn-guangzhou.aliyuncs.com
export OSSIR_OSS_REGION=cn-guangzhou
export OSSIR_OSS_AUTH_VERSION=v4
export OSSIR_OSS_ACCESS_KEY_ID=...
export OSSIR_OSS_ACCESS_KEY_SECRET=...
export OSSIR_OSS_BLOBS_BUCKET=your-blobs-bucket
export OSSIR_OSS_META_BUCKET=your-meta-bucket
export FC_REGION=cn-shanghai
export FC_CODE_BUCKET=your-code-bucket

make install
```

`make install` 会做两件事：

1. 安装 `ossir`
2. 构建 `ossir-fc`，打包上传到 OSS，然后创建或更新 FC 函数与 HTTP trigger

常用部署变量：

- `FC_FUNCTION_NAME`
  - 默认 `ossir-pull`
- `FC_TRIGGER_NAME`
  - 默认 `http`
- `FC_REGION`
  - 默认回退到 `OSSIR_OSS_REGION`，但建议显式设置为 FC 已开服地域，例如 `cn-shanghai`、`cn-hangzhou`、`cn-shenzhen`
- `FC_ENDPOINT`
  - 默认自动拼成 `fcv3.<region>.aliyuncs.com`
- `FC_CODE_BUCKET`
  - 用来存放 FC 代码包的 OSS bucket，默认回退到 `OSSIR_OSS_META_BUCKET`
- `FC_CODE_REGION`
  - 默认回退到 `FC_REGION`，建议与 `FC_CODE_BUCKET` 所在地域一致
- `FC_CODE_OBJECT`
  - 默认 `ossir/deploy/<function>.zip`
- `FC_TRIGGER_METHODS`
  - 默认 `GET,HEAD`
- `FC_MEMORY_SIZE`
  - 默认 `512`
- `FC_TIMEOUT`
  - 默认 `60`
- `FC_PORT`
  - 默认 `8080`

部署成功后，脚本会打印 HTTP trigger URL。直接访问：

```bash
curl https://<your-trigger>.fcapp.run/v2/
```

如果返回 `200`，说明 pull API 已经可用。

注意：

- FC 地域不必与 OSS bucket 地域一致。
- `FC_CODE_BUCKET` 最好放在 `FC_REGION` 同地域，否则创建函数时可能无法读取代码包。
- 如果你的 OSS 在 `cn-guangzhou`，而 FC 没在该地域开服，直接把 `FC_REGION` 设成一个已开服地域即可。

示例：

```bash
docker pull <your-trigger>.fcapp.run/demo/app:latest
```

如果后续需要用你自己的 registry 域名，可以在 FC 外层再绑定自定义域名或接入 API 网关；第一版不强制依赖这个步骤。

## 测试

本地测试：

```bash
go test ./...
```

真实 OSS e2e：

```bash
OSSIR_E2E=1 go test ./e2e -v
```

更多 e2e 说明见 [e2e/README.md](./e2e/README.md)。
