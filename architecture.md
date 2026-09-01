# OSSIR 架构说明

## 1. 目标与适用场景

OSSIR 的目标是用纯对象存储实现一个最小但可用的 OCI pull 面。

适用场景：

- 只需要标准 pull，不需要兼容 Docker Registry 的标准 push。
- 写路径可控，允许通过自定义 CLI 发布镜像。
- 希望避免引入数据库、消息队列和复杂控制面。
- 主要关心 `docker pull`、`ctr images pull`、`oras pull` 这类读路径兼容性。
- 后端先支持阿里云 OSS，未来希望扩展到更多对象存储。

非目标：

- 不实现标准 Registry push 协议。
- 不保证 tag 列表的强一致。
- 不追求多 writer 下的事务级并发控制。

## 2. 总体设计

系统分成两个入口：

- `cmd/ossir`
  - 负责发布、删除、刷新 `tags-index`、执行 GC。
- `cmd/ossir-fc`
  - 部署到阿里云函数计算 FC，提供标准只读 pull API。

核心逻辑分成三层：

1. `internal/store`
   - 对象存储抽象层，当前提供 OSS 实现。
   - 后续接入 S3 或其他对象存储时，主要在这一层扩展。
2. `internal/oci`
   - Registry 域模型。
   - 负责发布、删除、tag 解析、GC、`tags-index` 重建。
3. `internal/registry`
   - HTTP 协议层。
   - 把 OCI pull API 映射到 `internal/oci.Service`。

这三层刻意分离，是为了保证以后替换对象存储时，不需要改 CLI 和 pull API 的行为语义。

## 3. 数据模型

### 3.1 不可变内容层

所有 layer、config、manifest、index 都按 digest 存储：

```text
oci/blobs/<algo>/<prefix>/<hex>
```

关键性质：

- key 就是内容地址。
- 上传只允许首次写入，不允许覆盖。
- manifest 和 index 保存原始字节，pull 时原样返回。

保存原始字节是必要约束，因为 manifest digest 是对原始字节计算出来的；如果服务端重新序列化 JSON，digest 就会变化。

### 3.2 可变引用层

tag 不是直接指向 manifest digest，而是两级结构：

```text
oci/repos/<repo>/refs/tags/<tag>/revisions/<revision>.json
oci/repos/<repo>/refs/tags/<tag>/current.json
```

含义：

- `revisions/<revision>.json`
  - 每次发布生成一份不可变记录。
  - 记录目标 descriptor、发布时间、发布者等。
- `current.json`
  - 只记录“当前生效的是哪个 revision”。
  - 它是 tag 的唯一真相源。

这个设计的目的，是把“不可变历史”和“可变可见性”分开：

- 发布时先写 revision，再切 current。
- 删除时只删 current。
- GC 时只从 current 出发做可达性分析。

### 3.3 tags-index

`tags-index.json` 只是派生缓存：

```text
oci/repos/<repo>/meta/tags-index.json
```

它不是删除正确性的组成部分，也不是 pull 的真相源。

当前策略是：

- 发布和删除时只做失效，不做增量维护。
- 需要时由 CLI 显式重建。

这样做的原因：

- 避免把列表索引重新拉回核心写路径。
- 避免并发 publish/delete 导致索引丢更新。
- 索引错了只会影响 list 体验，不影响 pull 正确性。

## 4. 发布流程

`ossir push` 的流程：

1. 打开本地 OCI image layout。
2. 选择顶层 descriptor。
3. 递归收集 index/manifest/config/layer 所有依赖 blob。
   - index/manifest 读取并解析 JSON；
   - config/layer 从文件流式计算 digest 和核对大小，不把完整 blob 读入内存。
4. 按配置的并发度上传到对象存储的 digest key。
   - 使用 forbid-overwrite 语义，避免内容被覆盖。
   - 已存在时只做校验复用。
   - 瞬时网络/连接错误持续退避重试，避免长上传被 OSS 空闲连接或临时抖动打断。
5. 写入新的 `revision.json`。
6. 覆盖写 `current.json`，让新版本对 pull 可见。
7. 删除 `tags-index.json`，让列表缓存失效。

这个顺序保证了：

- blob 先就绪，后切可见性；
- 任意时刻中断都不会破坏已经可见的旧版本；
- 最多只会留下 orphan blob，由 GC 收敛。

## 5. Pull API 设计

当前只实现 pull 所需的最小标准接口：

- `GET/HEAD /v2/`
- `GET/HEAD /v2/<repo>/manifests/<tag|digest>`
- `GET/HEAD /v2/<repo>/blobs/<digest>`

### 5.1 manifest

`/manifests/<tag>` 的处理流程：

1. 读取 `current.json`。
2. 解析对应 `revision.json`。
3. 读取目标 digest 对应的原始 manifest/index 字节。
4. 返回原始字节，同时设置：
   - `Content-Type`
   - `Docker-Content-Digest`

### 5.2 blob

`/blobs/<digest>` 的处理流程：

1. 服务端验证 blob 是否存在。
2. 生成短期 signed URL。
3. 返回 `307 Temporary Redirect`。

这样做的目的：

- bucket 不需要公开读。
- 大文件下载不穿过 FC。
- 读取成本和吞吐压力落在 OSS 上，而不是服务实例上。

公网 pull 路径应让 `OSSIR_OSS_ENDPOINT` 使用公网 OSS endpoint。部署时也可以设置 `OSSIR_OSS_INTERNAL_ENDPOINT`，此时 `internal.*` 域名下的标准 `/v2/...` 会使用内网 OSS endpoint 生成 blob signed URL。跟随该重定向的客户端必须能访问对应地域的 OSS 内网地址。

## 6. 删除与 GC

### 6.1 删除

删除 tag 的最小操作只有一步：

- 删除 `current.json`

这是刻意设计的。

原因：

- 删除一旦成功，pull 立即 `404`。
- 删除路径不需要在线判断哪些 blob 可删。
- 删除失败面最小。

删除 repo 也同理：

- 只删除该 repo 下所有 tag 的 `current.json`。

### 6.2 GC

GC 使用延迟 mark-and-sweep：

1. 扫描所有 `current.json`。
2. 标记所有可达 `revision.json`。
3. 从可达 revision 递归标记所有可达 digest。
4. 删除不可达且超过 grace period 的 revision。
5. 删除不可达且超过 grace period 的 blob。

这里的 grace period 是必要约束。

目的：

- 保护“刚上传完 blob、但尚未切 current”的发布过程。
- 保护并发发布/删除时暂时不可达但仍可能很快变成可达的对象。

如果没有 grace period，写过程中中断很容易被误删。

## 7. 一致性模型

系统采用的是“受控写入 + 最终收敛”的模型，而不是数据库式事务模型。

明确约束如下：

1. `current.json` 是 tag 的唯一真相源。
2. `tags-index.json` 不是真相源，只是可重建缓存。
3. blob 永远按 digest 不可变写入。
4. delete/publish 并发对同一个 `repo:tag` 的结果是 LWW。
5. pull 正确性优先于管理面实时性。

这些约束是有意为之，不是妥协遗漏。

如果没有数据库和分布式锁，还想让架构简单，那么就必须：

- 缩小真相源数量；
- 把派生状态降级成缓存；
- 把在线复杂性转移到离线 GC 和重建。

## 8. 为什么 `tags-index` 要退化为重建

如果对 `tags-index` 做增量更新，会出现三个问题：

- 发布和删除都要同步写索引，写路径复杂度上升。
- 并发 publish/delete 容易出现丢更新。
- 删除是否成功会和索引状态耦合。

改成“失效 + 重建”后：

- 发布和删除只处理真相源。
- 索引即使丢了、旧了、错了，也可以重算。
- 索引错误不会影响 pull 和 GC。

代价只有一个：

- tag list 变成最终一致。

对这个项目来说，这是更合理的权衡。

## 9. 为什么删除只删元数据

如果删除路径同时做：

- 删除 tag
- 删除 revision
- 删除 blob
- 更新列表索引

那删除会变成多步流程，任何一步失败都会引入补偿逻辑。

当前方案只删 `current.json`，好处是：

- 删除立即生效；
- 失败可直接重试；
- 共享 blob 不会被误删；
- 中途崩溃也不会破坏最终收敛。

之后的 revision/blob 清理完全交给 GC。

## 10. 为什么这套设计适合未来扩展更多对象存储

因为核心依赖的是一组很弱、很普遍的对象存储能力：

- `Get`
- `Head`
- `Put`
- `Delete`
- `List`
- `SignedGetURL`
- 可选的禁止覆盖语义

没有引入数据库事务、消息队列、对象版本控制、对象锁等更强依赖。

因此未来扩展到更多对象存储时，主要需要保证两点：

- blob 层能提供稳定的不可变写语义；
- 读路径能提供 signed URL 或等价能力。

## 11. 目前实现刻意保留的边界

当前版本没有实现：

- 标准 push API
- tag list HTTP API
- 仓库列表
- 认证鉴权
- 细粒度并发冲突检测

这是为了先把“最小、稳定、可解释”的系统做出来。

第一版真正要保证的是：

- push 受控可用；
- pull 标准兼容；
- 删除立即对 pull 生效；
- orphan 最终被回收；
- 后续能扩展更多对象存储。
