能不能避开DB，用纯对象存储，例如s3，阿里云oss，实现一个image registry。push不需要兼容，只需要兼容pull。
元数据存储在json，通过Etag的compare and swap写。
上传layer的时候用一个CLI，传完了再写元数据让image可被发现。中途中断了产生的orphan object，就通过定期扫描去清理。
也就是上传用的是定制的CLI。但是读必须要docker registry compatible的，例如要支持multi-platform等。暂时认为对象存储可以公开读，无需鉴权。

我先核对两件关键约束：S3/OSS 现在对条件写和 ETag/CAS 的支持边界，以及 Docker Registry 在 pull 路径上真正必须满足的接口。这样可以直接判断这个方案哪些部分可行，哪些地方会踩坑。

结论已经比较清楚了：这条路能做，而且 pull 侧可以做到对 Docker/OCI 客户端兼容；真正的难点不是 layer 存储，而是“tag 到 manifest 的可见性切换”和“并发更新语义”。S3 这块条件写比较成熟，OSS 这块我看到公开文档里明确写得更多的是下载条件和防覆盖，写时 CAS 能力没有 AWS 那么直接清楚，所以如果你要跨 S3/OSS 统一做，最好把“原子切 tag”设计成尽量只依赖最弱能力。

已思考 25s

可以。这个方案在架构上是成立的，而且对你这个约束组合其实很合适：

上传路径不用兼容 Docker Registry，就可以把复杂的 blob upload session、chunk upload、cross-repo mount、monolithic upload 这些都砍掉。读取路径只做 OCI/Docker Registry V2 兼容，底层把 manifest、index、config、layer 全部落到对象存储，完全可行。OCI Distribution Spec 本身就是“分发 API”，并不要求后端一定是数据库；OCI image/index 只是若干 JSON 和 content-addressed blobs，multi-platform 也只是顶层再加一个 image index / manifest list 指向各平台 manifest。

我认为可以直接这么定性：
这是一个“只读兼容的 OCI registry gateway + object storage backend”，不是传统意义上完整可写的 registry。这个定位是对的。

最核心的设计是把数据分成两层。

第一层是不可变内容层，用 digest 作为主键。比如：
/blobs/sha256/ab/cdef...
里面放 layer、config、manifest、index 本体。因为 OCI manifest 和 layer 都是按 digest 引用的，所以这层天然适合对象存储；一旦写入就不改，只增不改。OCI manifest 描述单平台镜像，OCI image index 描述多平台入口，两者都只是 JSON blob。

第二层是可变引用层，也就是 tag -> digest 的映射。比如：
/repos/<repo>/refs/tags/<tag>.json
内容大概是：

{
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "digest": "sha256:...",
  "size": 1234,
  "updatedAt": "2026-04-18T23:00:00Z"
}

pull 一个 tag 时，你的 registry API 先读这个 ref JSON，再去对象存储取对应 manifest/index 返回给客户端。

这比直接让 tag 文件等于 manifest 本体更稳。原因是你以后要做灰度切 tag、回滚、附加元信息、审计、GC 标记时，单独一层 ref JSON 更好控制。

你提的“元数据存储在 JSON，通过 ETag compare-and-swap 写”是可以工作的，但我建议只把它用于 ref/tag 这一层，不要用于 blobs。blobs 天生 immutable，根本不需要 CAS；真正需要 CAS 的只有 tag 更新、repo 索引、GC mark state 这些可变对象。

S3 现在明确支持条件写。PutObject 和 CompleteMultipartUpload 可以带 If-Match，ETag 不匹配会返回 412 Precondition Failed，冲突场景还可能返回 409 ConditionalRequestConflict。所以在 S3 上做“读当前 ref ETag -> 写新 ref with If-Match”是正统做法。

阿里云 OSS 这块我不建议你直接假设“和 S3 一样完整支持写时 If-Match CAS”。我查到的公开文档里，明确写得比较清楚的是 PutObject、下载条件、以及 ETag 语义；其中 ETag 对单次 PutObject 上传通常就是内容 MD5，但对其他上传方式会变成按特定算法生成的唯一值，不应普遍当作内容哈希。至于“对现有对象做写时 If-Match CAS”这一点，公开文档不像 S3 那样清楚。

所以如果你要同时支持 S3 和 OSS，我建议把一致性模型按“最弱能力”来设计，而不是按 S3 的强能力设计。最稳的做法是：

对 blob/object：
只写一次，不覆盖。对象 key 直接按 digest 命名。上传完成后校验 digest，不一致就删掉重传。这样完全不需要 CAS。

对 tag/ref：
优先走单对象 CAS；如果 OSS 上不好做，就退化成“append-only revision + pointer switch”模型。也就是：

/repos/r/tags/latest/revisions/<uuid>.json 存每次发布记录
/repos/r/tags/latest/current.json 存当前 revision 指针

这样即便 current 指针切换不能强 CAS，你也仍然可以通过“发布端单 writer”或“版本号校验”把问题收敛住。你自己说上传是定制 CLI，那这很有现实意义：写路径你能控，就没必要为了强并发多 writer 去引入数据库。

你这个方案最适合的前提，其实正是：
“写入客户端是受控的，而且每个 repo:tag 同时只有一个发布者，或者你愿意接受最后写入者获胜。”

如果这个前提成立，就根本不需要把 ref 更新做成分布式数据库级别的强事务。

Pull 兼容方面，最少要实现这些 HTTP API：

GET /v2/ 用于探活
GET|HEAD /v2/<name>/manifests/<reference>
GET|HEAD /v2/<name>/blobs/<digest>

对 Docker 客户端，manifests 接口的 Accept 协商很重要。客户端可能要的是：

application/vnd.oci.image.index.v1+json
application/vnd.oci.image.manifest.v1+json
application/vnd.docker.distribution.manifest.list.v2+json
application/vnd.docker.distribution.manifest.v2+json

也就是说你的后端虽然可以统一保存 OCI 形式，但前端最好同时支持 OCI 和 Docker schema2 / manifest list 相关 media type 的读取与返回，不然有些 docker pull 和多平台工具会出兼容问题。manifest-tool 之类工具本身也要求 registry 至少兼容 OCI v1 或 Docker v2.2。

一个很实用的存储布局是：

/blobs/sha256/aa/aabbcc...                # 所有 layer/config/manifest/index 本体
/repos/<repo>/refs/tags/<tag>.json       # tag -> descriptor
/repos/<repo>/refs/digests/<digest>.json # 可选，加速校验/列举
/repos/<repo>/meta/repo.json             # 可选，repo 层元数据
/gc/marks/...                            # 可选，GC 用

其中 refs/tags/<tag>.json 内容存一个 descriptor 就够了：

{
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "digest": "sha256:...",
  "size": 2048
}

然后 registry 收到：
GET /v2/myapp/manifests/latest
就去读这个 tag JSON，得到 digest 和 mediaType，再去 /blobs/... 取真正的 index JSON 返回。

收到：
GET /v2/myapp/manifests/sha256:xxxx
就可以直接按 digest 取 blob。

收到：
GET /v2/myapp/blobs/sha256:yyyy
如果对象存储公开可读，最简单就是 307/302 redirect 到对象存储 URL。Distribution API 本身允许 blob pull 由后端重定向到 object storage。这样大流量 layer 下载根本不经过你的 registry 服务，成本和吞吐都好很多。

你的“上传 layer 先传对象，最后写元数据让 image 可被发现”这个发布流程也是对的，而且我建议明确成两阶段发布：

第一阶段，staging upload：
CLI 上传所有 layer、config、manifest、index 到 /staging/... 或直接上传到最终 /blobs/... key。

第二阶段，publish：
CLI 校验所有依赖对象都存在且 digest 正确，然后原子地更新 tag ref。

只要 tag ref 没切过去，镜像就“不可见”；一旦切过去，新镜像立刻可被 pull。这个模型非常干净。

这里还有一个关键建议：
manifest/index 也要按 digest 存成 blob，而不是只存业务 JSON 元数据。因为客户端 pull manifest 时，Registry 返回的是规范里的原始 manifest 内容，Digest 也是对这份原始字节算出来的。你如果把 manifest 重新序列化，digest 就可能变了。要保存“原始字节”，并在 GET manifest 时原样返回。

你说 orphan object 通过定期扫描清理，这也成立。但不要做“全桶深扫 + 递归反查 tag”这种非常重的 GC。更好的方式是 mark-and-sweep：

先从所有 tag refs 出发，标记可达的 top-level descriptor；
递归解析 image index -> image manifest -> config/layers，把所有 digest 标出来；
最后把 blobs 中未被标记、且超过保护窗口的对象删掉。

保护窗口要有，比如 24h 或 7d，不然可能误删“刚上传完但还没 publish”的内容。

如果你坚持不用任何 DB，我建议再加两个工程性约束，不然以后会疼：

第一，禁止在线列仓库 / 列 tag，或者把它定义成“弱一致、尽力而为”。
因为没有数据库时，docker pull repo:tag 很容易支持，但 list all tags for repo 会逼你维护额外索引。如果必须支持 tags list，就单独维护一个：
/repos/<repo>/tags/index.json
然后由 CLI 在 publish 时顺带更新。这个 JSON 可以 CAS 写；失败就重试。只是这个索引始终只能做到最终一致。

第二，repo:tag 的写入者数量要受控。
如果多个 CI 同时发布同一个 tag，而你又没有数据库锁，那不管是 S3 CAS 还是 OSS 近似实现，复杂度都会急速上升。最现实的是把 latest 这类 tag 的写入串行化，或者干脆让 CLI 默认发布 immutable tag，例如 git sha/tag，再单独一步 promote 到 latest。

我会把这个方案的可行性和风险总结成下面这样。

可行的部分：

可以不用 DB，仅靠对象存储做一个只读兼容的 OCI/Docker Registry。
可以支持 multi-platform，只要实现 image index / manifest list。
可以让 layer/blob 下载直接 redirect 到对象存储。
可以用“先上传 blob，后切 tag ref”的方式保证镜像发布原子可见。
这些都没有本质问题。

真正的风险点：

一是 OSS 的写时 CAS 语义公开文档没有 AWS S3 那么清晰，跨云统一设计时不能过度依赖 ETag compare-and-swap。

二是没有 DB 时，tag list、repo list、GC、并发 publish 都会变成“靠附加 JSON 索引和约束流程解决”的问题，而不是“天然有查询能力”的问题。

三是 ETag 不能一概当 digest。尤其多段上传或不同对象存储实现下，ETag 只是对象版本/校验标识，不总是内容哈希。内容寻址仍然必须以 OCI digest 为准。

所以我的结论是：

能做，而且我认为这是个不错的 MVP 路线。
但前提是你接受它是“受控写入、强 pull 兼容、弱管理面”的 registry。

如果你要一个更稳的版本，我建议你定下面这几个边界：

只支持 pull，不支持标准 push。
只保证 GET /v2/, GET/HEAD manifests, GET/HEAD blobs。
所有 blobs immutable，key=OCI digest。
tag 更新仅由你的 CLI 执行，尽量单 writer。
manifest 原始字节必须保存。
blob 下载直接 302/307 到 OSS/S3。
tag list 作为附加能力，最终一致。
GC 做延迟 mark-and-sweep，不做实时删。

这是一个工程上很干净的切法。

如果你要，我下一条可以直接给你一版最小可用的 Go 接口设计，包含对象 key 组织、publish CLI 流程，以及 pull 侧的几个 HTTP handler。

暂时不用支持s3，只支持oss就可以，应该怎么设计

我先按“只支持 OSS、只兼容 pull、写路径完全自定义”这个前提收敛成一个最小设计。重点会放在三个地方：对象组织、tag 发布原子性、以及 pull API 该实现到什么程度。

已思考 21s

如果只支持 OSS，我会把它设计成一个“读兼容 OCI/Docker Registry、写完全自定义的发布系统”。这样问题会简单很多，而且很适合 OSS。

先说结论：不要把它设计成“一个对象存储里随便放些 JSON，再临时拼成 registry”。更稳的做法是把它拆成两层。

第一层是不可变内容层，按 digest 存储所有 blob。这里包括 layer、config、单平台 manifest、multi-platform 的 image index。OCI image manifest 描述单平台镜像，image index 用来指向多个平台的 manifest，所以 multi-platform 天然就是“一个 index blob 指向多个 manifest blob”。

第二层是可变引用层，只存 repo/tag 到顶层 descriptor 的映射，也就是 tag -> digest。Pull 一个 tag 时，你的服务先读这个 tag 引用，再去 OSS 取对应 manifest 或 index 返回给客户端。Registry V2 / OCI distribution 的 pull 核心接口就是 /v2/、/manifests/<reference> 和 /blobs/<digest>，所以这个映射层就是整个系统唯一需要“改”的地方。

我建议直接用下面这种 key 布局：

oci/
  blobs/
    sha256/ab/abcdef...                # layer/config/manifest/index 原始字节
  repos/
    <repo>/
      refs/
        tags/
          <tag>.json                   # tag -> descriptor
      meta/
        tags-index.json                # 可选，列 tag 用
  staging/
    uploads/
      <upload-id>/...                  # CLI 临时上传区，可选

blobs 这一层一定要内容寻址，key 直接由 digest 决定，例如：
oci/blobs/sha256/ab/abcdef...

这样有几个好处。第一，天然去重。第二，blob 永远不覆盖。第三，GC 很容易做。第四，上传失败最多留下 orphan blob，不会破坏现有镜像。

refs/tags/<tag>.json 我建议长这样：

{
  "schemaVersion": 1,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "digest": "sha256:1234...",
  "size": 2789,
  "createdAt": "2026-04-18T23:40:00Z",
  "revision": "20260418T234000Z-3f6e2b4a"
}

这里的 mediaType 很重要，因为客户端可能 pull 到的是单平台 manifest，也可能是 multi-platform index。OCI 和 Docker Registry 都依赖 media type 做协商。

核心原则是：blob 不覆盖，tag 才覆盖。

OSS 默认同名对象会被覆盖，但它支持 x-oss-forbid-overwrite，而且这个能力适用于 simple upload、copy 和 multipart upload。也就是说，对 blob 这一层你完全可以要求“只允许首次写入，不允许覆盖”，这正适合 digest-keyed storage。

所以 blob 上传流程我会这样定：

第一步，CLI 计算本地 layer/config/manifest/index 的 sha256 digest。
第二步，检查 oci/blobs/... 是否已存在。存在就跳过。
第三步，不存在则上传到最终 key，并带 x-oss-forbid-overwrite=true。
第四步，上传后校验对象大小和 digest。
第五步，所有依赖 blob 都确认存在后，再发布 tag。

这里有个细节必须注意：OSS 的 ETag 不能拿来当 OCI digest。官方文档明确说，PutObject 创建的对象 ETag 是内容 MD5，但通过其他方式创建时，ETag 只是按特定算法生成的唯一值；multipart 上传时每个 part 有自己的 ETag，最终对象也不能简单等同于文件内容哈希。你的 registry 必须以 OCI 的 sha256 digest 为准，不能把 OSS ETag 当内容地址。

所以 digest 应该怎么来？
由你的 CLI 自己算。OSS 只是存储后端，不负责做 OCI digest 的真相来源。

然后说 tag 发布。

如果你不准备支持多个 writer 同时改同一个 tag，那最简单也最稳的方式不是依赖 ETag CAS，而是直接把“发布者单写”做成系统假设。因为 OSS 文档公开写得很清楚的是下载条件和防覆盖；我没有看到像 S3 那样清楚、完整的“PutObject 对现有对象做 If-Match CAS 覆盖”的主文档说明，所以我不建议把核心一致性建立在一个公开语义不够明确的能力上。OSS 明确支持的是基于 ETag 的条件下载，以及通过 GetObjectMeta 获取对象的 ETag、大小、修改时间。

因此对 tag 层，我更建议用“不可变 revision + 可变 current”的设计，而不是直接硬改 <tag>.json：

oci/repos/<repo>/refs/tags/<tag>/revisions/<revision>.json
oci/repos/<repo>/refs/tags/<tag>/current.json

发布时：

先写 revisions/<revision>.json，这个对象永远不改。
再覆盖写 current.json，内容仅仅是：

{
  "revision": "20260418T234000Z-3f6e2b4a"
}

读 tag 时：

先读 current.json，拿到 revision。
再读 revisions/<revision>.json，拿到真正 descriptor。
再去 blobs/... 取 manifest/index。

这么设计有几个好处。

第一，current 是个很小的指针对象，切换很轻。
第二，即使切换过程中失败，旧 revision 还在，不会损坏历史。
第三，将来要做审计、回滚、发布记录，很容易。
第四，就算没有强 CAS，也只会影响“谁最后成为 current”，不会污染 manifest/blob 数据。

如果你可以约束“同一 repo:tag 同一时间只有一个 CLI 在 publish”，这个方案已经足够稳。对你这种自定义写路径，这是最值得换取的简化。

如果你非常在意误覆盖，可以再加一层软锁，例如：

oci/repos/<repo>/locks/tags/<tag>.json

CLI 发布前先创建一个短期 lease 对象，内容带 owner 和 expireAt；发布结束再删。这个锁不是强分布式锁，因为 OSS 默认不是数据库，但在“写入端可控”的前提下已经很够用。更简单一点，甚至可以直接把 CI 层做串行，同一 tag 不并发发布。

Pull 服务端我建议只实现这几个接口：

GET /v2/
返回 200，表示 registry 存活。

GET /v2/<name>/manifests/<reference>
如果 <reference> 是 tag，就走 refs 解析。
如果是 digest，就直接读 blobs/...。
返回原始 manifest/index 字节，Content-Type 必须等于其 media type，Docker-Content-Digest 最好也带上。

HEAD /v2/<name>/manifests/<reference>
同上，但不返回 body。

GET /v2/<name>/blobs/<digest>
直接 302/307 redirect 到 OSS 公网对象地址。

HEAD /v2/<name>/blobs/<digest>
可以自己查 OSS metadata 后返回头，也可以不做 redirect，直接由服务返回大小、digest 相关头。

这已经足够支持普通 pull 和 multi-platform pull 了，因为 Docker/OCI 客户端会先请求顶层 manifest/index，再按其中 descriptor 拉各层 blob。

这里还有一个非常重要的实现细节：manifest/index 必须存“原始字节”。

不能把 JSON parse 完再 marshal 一遍，因为 OCI digest 是对字节流算的。你一旦重排 JSON key 或改空格换行，digest 就会变，客户端拿到的 Docker-Content-Digest 也会不一致。最稳的做法就是 CLI 生成 manifest/index 原始 bytes，算 digest，然后原样上传保存；读取时原样返回。

上传端的完整流程，我建议是这样：

CLI 读本地镜像布局，得到每个平台 manifest、config、layers。
对每个 layer/config/manifest/index 计算 sha256 digest。
逐个上传到 oci/blobs/...，一律 forbid-overwrite。
上传完成后，对顶层对象生成一个 revision JSON。
写入 refs/tags/<tag>/revisions/<revision>.json。
最后覆盖 refs/tags/<tag>/current.json。
可选：顺手更新 tags-index.json。

这就是你的“先传内容，最后让 image 被发现”的正式化版本。

再说 tags list。

如果你只想先支持 pull，其实可以完全不做 tag listing。Docker pull 不依赖它。等后面需要 UI 或管理面时，再维护一个：
oci/repos/<repo>/meta/tags-index.json

内容类似：

{
  "tags": ["latest", "v1.2.3", "sha-abc123"],
  "updatedAt": "2026-04-18T23:40:00Z"
}

这个对象是弱一致的。发布成功后顺手更新，偶尔丢一次更新也不影响 pull；定期离线修复一次就行。没有 DB 的系统就该这么想，别把 list 功能设计成真相来源。

GC 我建议做成延迟 mark-and-sweep。

从所有 current.json 出发，找到每个 tag 当前 revision。
从 revision 取到顶层 digest。
如果是 index，就递归标记它引用的 manifest。
manifest 再标记 config 和 layers。
最后遍历 blobs/，把不在 reachable set 且早于保护窗口的对象删掉。

保护窗口至少 24 小时，我更倾向 3 到 7 天。因为你会有中断上传、发布脚本半途失败、或者刚上传完尚未切 current 的场景。

如果你想进一步提高可恢复性，可以开 OSS bucket versioning。OSS 开启 versioning 后，每次覆盖和删除都会保留历史版本，这对 current.json 这种小指针对象特别有价值；但要注意，开启 versioning 后，x-oss-forbid-overwrite 对同 key 覆盖的保护会失效，所以我不建议把 versioning 开在放 blobs 的 bucket 上。

所以更好的做法是分两个 bucket：

一个 immutable bucket，存 blobs/，不开 versioning，强制 forbid-overwrite。
一个 metadata bucket，存 refs/ 和 meta/，可以考虑开 versioning。

这样你的系统会清晰很多。

最终我会给你一个很明确的推荐架构：

registry-blobs bucket
只存 oci/blobs/...
不开 versioning
所有上传都 x-oss-forbid-overwrite=true

registry-meta bucket
只存 oci/repos/...
可以开 versioning
允许覆盖 current.json、tags-index.json

前端一个很薄的 Go 服务，职责只有：

解析 HTTP Registry API。
读 registry-meta 的 tag 指针。
读 registry-blobs 的 manifest/index。
对 blob 请求做 redirect 到 OSS。
可选做一点缓存。

这样做的优点是结构极其清楚，错误域分离，未来要迁移到 S3 也很容易。

如果你现在要的是“先做 MVP，不想过度设计”，那我建议你第一版就只做这些边界：

支持 pull，不支持标准 push。
支持单平台和 multi-platform。
支持 tag 和 digest pull。
不做 auth。
不做 catalog。
不做 tags list。
不做 referrers。
不做强并发 tag 写。
发布由自定义 CLI 串行执行。

这版已经能跑，而且技术风险很低。

下一步如果你愿意，我可以直接给你一版具体的 Go 数据结构和 HTTP handler 设计，包括 current.json / revision.json 的 schema，以及 publish CLI 的伪代码。

搜一下阿里云OSS写入时的If-Match和 Get的if-unmodified-since具体行为是什么？对我们系统设计有什么帮助？

结论先说清楚：
OSS 不支持写入时的 If-Match / If-Unmodified-Since（PutObject 不支持任何条件写），但GET/HEAD 支持 If-Match / If-Unmodified-Since 等条件读取。这对你的系统设计影响非常大，直接决定了“不能用 OSS 做 CAS 写”。

下面拆开讲清楚行为 + 对你设计的意义。

一、写入（PutObject）——没有 CAS 能力

关键结论：

OSS 的 PutObject 不支持 If-Match / If-Unmodified-Since / If-None-Match 等条件参数

也就是说：

❌ 不支持 “只有当 ETag = X 才覆盖”
❌ 不支持 “只有当对象没被修改才写”
❌ 不支持 “不存在才写（If-None-Match: *）”

请求会直接报：

NotImplemented
👉 这意味着什么

你原本的设计：

“用 ETag 做 compare-and-swap 写 metadata JSON”

在 OSS 上 不可行。

因为 CAS 写的基本形式是：

PUT object
If-Match: old-etag

OSS 不支持。

👉 OSS 唯一能用的“写保护能力”

只有这个：

x-oss-forbid-overwrite: true

行为：

如果对象已存在 → 写失败
如果不存在 → 写成功

但注意：

❗ 不支持“基于版本更新”
❗ versioning 开启时失效
👉 总结写语义
能力	OSS 是否支持
CAS（If-Match）	❌
乐观锁更新	❌
If-None-Match	❌
防覆盖写	✅（弱）
append	❌

👉 本质：OSS 不是 KV store，没有原子更新语义

二、读取（GET / HEAD）——支持条件判断

OSS 在 GET 上是完整支持 HTTP 条件语义的。

1. If-Match

行为：

ETag 匹配 → 200 + 返回内容
不匹配 → 412 Precondition Failed
2. If-Unmodified-Since

行为：

对象修改时间 ≤ 指定时间 → 200
否则 → 412
3. If-None-Match
匹配 → 304 Not Modified
不匹配 → 200
4. If-Modified-Since
修改过 → 200
没修改 → 304
👉 本质

GET 支持的是：

👉 缓存一致性 + 条件读取
👉 不是写一致性

三、对你 registry 设计的实际影响（关键）

这是重点。

1️⃣ 你不能做 CAS tag 更新

你原本想：

read tag.json (etag = A)
write tag.json with If-Match: A

👉 OSS 不支持 → 直接 invalid

2️⃣ 你必须接受这个现实：

👉 tag 更新不是原子的

3️⃣ 正确做法：避免“更新”，只做“切指针”

也就是我之前建议的结构：

refs/tags/<tag>/revisions/<rev>.json   (immutable)
refs/tags/<tag>/current.json           (small pointer)
发布流程：
写 revision（永远不改）
覆盖写 current.json
👉 为什么这个模型在 OSS 下成立

因为：

不依赖 CAS
不会破坏旧数据
写失败只影响“是否切换成功”

👉 即使并发：

最坏情况：最后写入者 wins
不会出现数据损坏
4️⃣ 你不能实现强一致多 writer

在 OSS 上：

👉 不存在安全的多 writer tag 更新方案

除非：

引入 DB（你不想）
或引入外部锁（Redis / etcd）
👉 所以必须加约束：
每个 repo:tag 单 writer
或 CI 串行发布
5️⃣ blob 层设计完全 OK

你设计的这一点是对的：

layer 先上传 → metadata 最后写

因为：

blob immutable
不需要 CAS
OSS 很适合做 content-addressable store
6️⃣ GET 条件能力可以用在哪里？

虽然写不能 CAS，但 GET 条件还是有价值：

用途1：缓存优化

registry → OSS：

If-None-Match: etag

👉 避免重复读取 manifest

用途2：弱校验（不是一致性）

可以在 publish 前做：

HEAD object (check ETag / Last-Modified)

但注意：

👉 这只是检测，不是锁

7️⃣ ETag 的一个坑（很关键）

OSS 文档明确：

PutObject → ETag ≈ MD5
multipart → ❌ 不等于 MD5
copy → ❌ 不等于 MD5

👉 所以：

ETag ≠ OCI digest

不能用来做内容寻址。

四、设计建议（基于 OSS 现实能力）

这是最重要的结论部分。

✔️ 推荐最终模型
1. blob（immutable）
key = digest
forbid overwrite
不用 CAS
2. tag（mutable pointer）
不用 CAS
用 revision + current 模型
3. 写入模型
单 writer（强约束）
或 last-write-wins（可接受）
4. 一致性模型

你系统本质是：

👉 eventual consistency + atomic visibility

不是：

👉 强一致 KV store

五、关键 takeaway（给你决策用）

一句话总结：

👉 OSS 可以做 registry storage，但不能当数据库用

更具体一点：

能力	结论
blob storage	完美
manifest storage	完美
tag mapping	可以（但弱一致）
CAS / 事务	不支持
多 writer	不安全
六、如果你要极简 MVP

我会建议你：

不做 CAS
不做锁
不做并发写
直接：
upload blobs
upload revision
overwrite current.json

然后：

👉 CI 层保证串行

如果你下一步要优化，我可以帮你设计一个：

“无 DB 的弱一致 tag 锁”
或“基于对象存储的 lease 机制（近似）”

但建议先不要做，复杂度不值。

能保证拉取正确性和垃圾回收干净吗？限制是不是只允许单写？

我核对两件事再给你一个明确边界：OSS 的一致性模型能不能支撑“pull 一定对”，以及在没有 DB 的前提下 GC 能否做到真正干净。然后我会把“单写是不是硬限制”讲成可执行的规则。

已思考 11s

能，但要把“正确性”和“干净”拆开说。

拉取正确性可以做得很强。垃圾回收可以做得足够干净，但在“纯 OSS、无 DB、无强锁”的前提下，想做到绝对干净，必须加一些发布约束和保护窗口。单写不是唯一可能方案，但对你这个系统，它基本是最合理的硬约束。OSS 本身对对象操作是高一致性的，这对读路径是有利的；OCI pull 又是按 digest 拉 manifest 和 blobs，本身就适合 immutable blob 存储。

先说拉取正确性。

只要你把系统设计成“blob 永远不可变，tag 只是指针”，pull 可以保证正确。因为 OCI 的 manifest、index、config、layer 都是内容寻址对象；客户端按 manifest 里的 digest 去拉后续对象。你的服务只要保证三件事：第一，manifest/index 原始字节按 digest 存储且不重写；第二，tag 切换只在所有依赖 blob 都已经上传完成后发生；第三，返回的 manifest/index 原样返回，不重新序列化。这样 tag 指到哪一个顶层 digest，客户端就会稳定地拉到那棵内容树。OCI Distribution Spec 本身就是围绕 digest 和 descriptor 在工作。

所以发布流程必须是两阶段，而不是边上传边暴露。正确顺序应该是：先把所有 layer、config、manifest、index 上传到 blob 区；校验它们都存在；再写一个 immutable revision；最后才更新 tag 的 current 指针。这样在任意时刻，tag 要么还指向旧版本，要么已经完整切到新版本，不会出现“tag 已可见但依赖 blob 还没传完”的半成品状态。这个性质不依赖 DB，靠发布顺序就能拿到。

这里真正不能保证的，不是 pull 正确性，而是“多个 writer 同时改同一个 tag 时，谁赢”的强一致性。因为 OSS 不适合当带 CAS 的元数据存储来做多写者竞争控制。你前面关注的 If-Match 写入语义在 OSS 上不可用，所以不能靠对象存储原生能力做乐观锁更新。没有外部锁或数据库时，同一个 tag 并发发布的结果只能设计成 last-writer-wins，或者在系统外部串行化。这个限制主要影响 tag 更新的一致性，不影响已经发布完成的 digest 树本身是否可正确拉取。已发布的 blob 只要 immutable，pull 仍然是对的。

再说垃圾回收。

如果你把 blobs 都按 digest 存储且永不覆盖，GC 理论上可以做成标准的 mark-and-sweep：从所有 repo 的所有 tag current 指针出发，找到每个顶层 revision，再递归解析 index、manifest，把所有可达 digest 标出来；最后删除不可达且超过保护窗口的 blobs。这条路在逻辑上是正确的。OCI 的对象引用关系本来就是一张有向可达图。

但“能不能清理得干净”要看你愿不愿意接受两个约束。

第一个约束是保护窗口。因为会有上传中断、CLI 发布到一半、或者 current 切换刚发生但扫描器还没看到的情况。哪怕 OSS 对对象操作是高一致的，GC 也不应该扫描到一个暂时不可达的 blob 就立刻删。最稳的做法是只删除“不可达并且最后修改时间早于保护窗口”的对象，比如 24 小时到 7 天。这样 orphan 最终会清干净，但不是实时干净。

第二个约束是 GC 期间不要有自由并发发布，或者至少要把发布和 GC 做成“世代化”。否则会有经典竞态：GC 在时刻 T 做标记时，某个新 revision 还没切 current，于是那批新 blobs 在这次扫描里看起来不可达；如果你没有保护窗口，GC 就可能误删它们。解决方式有三种。最简单的是发布和 GC 串行；更实用的是保留较长保护窗口；再高级一点的是给每次发布打一个 creation timestamp / generation，GC 只收比上次完整标记周期更老的不可达对象。这样无 DB 也能很稳。

所以结论是：

拉取正确性，能保证，只要你采用 immutable blobs + 完整上传后再切 tag 的发布模型。

垃圾回收，能做到最终干净，但要靠延迟删除和流程约束，不能追求“即时且绝对干净”。

单写是不是硬限制？对“同一个 repo:tag”来说，我建议是硬限制。不是因为技术上完全没别的办法，而是因为在纯 OSS 下，想安全支持多 writer，你就得额外引入数据库、分布式锁，或者把 tag 更新协议做得很复杂。你的目标既然是“避开 DB”，那最划算的边界就是：

同一个 digest/blob：天然多写无害，因为 key=digest，重复上传最多浪费带宽。
同一个 repo 的不同 tag：可以并行写，互不影响。
同一个 repo:tag：限制单写，或者明确 last-writer-wins。

这就是最合理的约束面。

如果你要一个我认为最稳、又不重的规则集，就是这几条：

blobs 按 digest 命名，永不覆盖。
tag 不直接存 manifest，而是 current -> revision -> descriptor。
publish 必须先上传完整内容，再切 current。
GC 只删“不可达且老于保护窗口”的 blobs。
同一个 repo:tag 只允许单写。
不同 tag 可以并发。

按这套做，pull 正确性是强的，GC 是最终一致且可控的，系统复杂度也不会爆。

last-writer-win能展开说说吗？

“last-writer-wins”（LWW）在这里不是一个抽象概念，而是你在没有 CAS / 锁 / DB 的前提下，对 tag 更新语义做出的明确选择：
同一个 repo:tag 被并发发布时，谁最后成功写入 current.json，谁就定义了这个 tag 的最终指向。

1. 在你这个设计里的具体落地

你当前模型是：

refs/tags/<tag>/revisions/<rev>.json   (immutable)
refs/tags/<tag>/current.json           (mutable pointer)

两个并发发布者 A / B：

A 发布 revision revA（完整上传 blobs → 写 revisions/revA.json）
B 发布 revision revB

然后：

A 写 current.json -> revA
B 写 current.json -> revB

如果顺序是：

A 写 current 成功
B 覆盖写 current

最终：

tag -> revB

👉 B 赢（last writer）

反过来：

B 写
A 覆盖

👉 A 赢

没有冲突错误，没有失败重试，只有覆盖

2. 为什么这是唯一“自然”的语义

因为 OSS 不提供：

❌ If-Match（CAS）
❌ 乐观锁
❌ 原子 compare-and-set

你唯一能做的写操作是：

PUT current.json   (直接覆盖)

所以系统自然退化成：

“写入顺序 = 决定顺序”

这本质上是：

👉 register semantics（寄存器语义）

3. LWW 在 registry 场景里的含义

对 Docker / OCI 来说：

docker pull repo:latest

你返回的是：

current.json -> revX -> digestX

LWW 的含义是：

👉 latest 是一个“浮动引用”，没有强一致定义

这和现实中的 Docker Hub 是一致的：

latest 本来就不是稳定版本
CI/CD 里就是不断覆盖
4. LWW 的好处（非常关键）
1️⃣ 不需要任何协调
不需要锁
不需要 DB
不需要分布式协议
2️⃣ 写路径极简

发布流程就是：

upload blobs
write revision
overwrite current.json
3️⃣ 不会破坏数据

因为：

revision immutable
blobs immutable

即使冲突：

👉 只影响“指向谁”，不会损坏内容

4️⃣ 天然支持重试

CLI 可以：

失败 → 重试写 current

不会出错，只会变成新的 winner

5. LWW 的问题（必须清楚）
❗ 1. 不可预测

两个 CI 同时发：

A 发布 v1
B 发布 v2

最终 latest 指向谁：

👉 不可预测

❗ 2. 不可检测冲突

没有：

“写失败”
“冲突错误”

所以：

👉 你甚至不知道被覆盖了

❗ 3. 不适合“语义敏感 tag”

例如：

stable
prod
release

这些 tag：

👉 你通常希望“受控更新”

6. 如何正确使用 LWW（实践建议）
✔️ 方案一：限制单写（推荐）
repo:tag → 单 writer

例如：

CI 保证串行
或每个 tag 只由一个 pipeline 写

👉 LWW 退化为 deterministic

✔️ 方案二：只对“非关键 tag”使用
latest → LWW
sha-xxx → immutable
v1.2.3 → immutable

👉 大多数 registry 实际就是这样

✔️ 方案三：tag 分层
build-123      (CI 写)
latest         (promote 写)
prod           (人工/发布系统写)

👉 把竞争隔离

✔️ 方案四：加软保护（可选）

可以在 current.json 里加：

{
  "revision": "...",
  "updatedBy": "ci-123",
  "updatedAt": "...",
  "version": 17
}

CLI 发布时：

先 GET current
检查 version / updatedBy
再决定是否覆盖

👉 这不是强一致，只是“人为约束”

7. 一个更高级的变体（如果你以后要升级）

如果你未来想减少 LWW 风险，可以用：

“append-only + pointer CAS 模拟”
revisions/
  0001.json
  0002.json
current.json

CLI：

1. 读 current (rev=0001)
2. 写 0002
3. 再读 current
4. 如果没变 → 覆盖
5. 如果变了 → 冲突 → 决策

👉 这叫“应用层 CAS”

但注意：

👉 不是原子
👉 只是降低冲突概率

8. 总结（核心结论）

LWW 在你系统里的本质：

👉 tag 是一个“最后写入覆盖”的指针

它带来的结果：

✔ 极简架构（无 DB）
✔ 数据永远安全（immutable blob）
✔ 发布流程简单
❗ tag 不具备强一致语义
❗ 并发写不可预测
9. 最推荐的策略（给你直接决策用）

我建议你这样定规则：

1. blobs immutable（digest key）
2. revision immutable
3. current = LWW pointer
4. repo:tag 单 writer（强约束）
5. latest / dev 允许 LWW
6. version tag 永远 immutable

这样：

👉 你既保留了极简架构
👉 又避免了 LWW 的坑

如果你愿意，我可以帮你把这个设计扩展成：

完整 publish CLI 协议
tag promote（dev → prod）
无 DB 的“准锁”机制

这些是下一步可以做的优化。

那我感觉一般的tag做LWW也没什么问题？
已思考 4s

对，大多数普通 tag 用 LWW 确实没什么大问题。

因为 tag 本质上就是一个“名字到某个 digest 的可变映射”。像 latest、dev、main、nightly、test 这种 tag，天然就是漂移的，用户通常也默认它会被后续发布覆盖。OCI / Registry 的拉取本来就是“先解析 tag，再拿到当前对应的 manifest 或 index”，所以把 tag 视为一个会变的指针，在语义上是成立的。

真正的问题不在于“能不能 LWW”，而在于“这个 tag 有没有业务承诺”。
如果一个 tag 只是开发流里的浮动入口，LWW 很自然。
如果一个 tag 被赋予了发布语义，比如 prod、stable、release、2026-q2-approved，那它虽然技术上也能 LWW，但组织上通常不希望它无提示地被覆盖。这里不是 registry 兼容性问题，而是发布治理问题。

所以最实用的划分通常是这样：

latest、edge、dev、nightly、分支 tag，这些可以直接 LWW。
版本号 tag，比如 v1.2.3、commit SHA tag，比如 sha-abc123，最好 immutable。
少数高价值环境 tag，比如 prod、stable，可以仍然是可变的，但更新动作应当单独受控，而不是任意 CI 都能写。

你这个系统里，LWW 之所以好用，是因为它只会影响“tag 最终指向谁”，不会破坏底层内容。blobs、manifest、index 都是 immutable；发布流程又是“先上传完整内容，再切 tag 指针”。因此即使两个发布者争抢同一个 tag，最终最多是“谁最后覆盖了 current.json”，而不是镜像内容损坏或 pull 到半成品。OSS 很适合做这种 immutable object 存储，但不提供你需要的写时 CAS 去做强一致 tag 更新，所以 tag 层用 LWW 是很自然的退化。

我的建议不是“所有 tag 都别 LWW”，而是“默认允许普通 tag LWW，只把少数 tag 升级成受控资源”。这样系统最简单，也最符合用户预期。

一个很实用的规则集可以是：

开发 tag 默认 LWW。
版本 tag 一经创建不可改。
环境 tag 允许改，但只能由 promote 流程改。
同一个 repo:tag 仍然尽量单写，至少在 CI 层串行。

这样你既保留了无 DB 的简单设计，又不会把关键 tag 变成不可预测的竞争点。

如果你愿意，我下一条可以直接把 tag 分级策略和对应的 publish / promote 流程写成一版具体规则。

我觉得所有tag都可以LWW可以接受，因为实际上，tag都是能覆盖的。你说的tag不能覆盖很多image registry好像也是不支持
已思考 6s

对，这个判断我基本同意。

从协议和实际使用上说，tag 本来就是可变引用，不是内容本体。真正不可变的是 digest；tag 只是“一个名字当前指向哪个 digest”。所以把所有 tag 都当成 LWW，在模型上完全说得通，而且和很多团队的实际使用方式是一致的。

我前面强调“有些 tag 最好不要随便 LWW”，更多是在说治理习惯，不是在说协议层必须这样。技术上你当然可以让所有 tag 都可覆盖。只要你接受这件事的含义：

同一个 tag 并发发布时，最终谁生效取决于最后一次写入。
用户通过 tag 拉取到的内容不是稳定承诺，稳定承诺应该看 digest。
如果有人需要“绝对固定版本”，就应该 pull digest，或者使用你约定的版本化 tag 但不依赖系统强制保护。

其实这反而让系统边界更清楚：

digest 是真相，immutable。
tag 是入口，mutable，LWW。

这样你的实现可以非常干净：

blobs、manifest、index 全都按 digest 存，永不覆盖。
tag 只维护一个 current pointer，直接覆盖即可。
revision 可以保留，也可以不保留；保留的话方便审计和回滚，不保留也不影响 pull 正确性。

如果你连 revision history 都不太在意，最简版本甚至可以是：

/repos/<repo>/tags/<tag>.json

内容直接是：

{
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "digest": "sha256:...",
  "size": 1234,
  "updatedAt": "2026-04-19T10:00:00Z"
}

发布流程就是：

先上传所有 blobs。
确认顶层 manifest/index blob 已存在。
最后直接覆盖 tag.json。

这就已经是一个完整可用的 LWW tag 模型了。

在这个前提下，你系统里真正要保证的不是“tag 不能被覆盖”，而是两件事：

第一，tag 只能指向一个已经完整存在的顶层 digest。
第二，GC 不能把仍然被任何 tag 或历史保留策略引用的 blob 删掉。

只要这两点成立，所有 tag 都 LWW 完全没问题。

所以如果你决定统一采用这个原则，我建议直接把规则写死成：

所有 tag 都允许覆盖。
tag 更新语义就是 LWW。
稳定性由 digest 保证，不由 tag 保证。
如需回滚，靠重新把 tag 指回旧 digest。

这会让你的系统比“有些 tag 特殊、有些 tag 不特殊”更简单一致。

如果你要，我可以下一条直接给你一个“纯 OSS + 全 tag LWW”的最小完整设计稿，包括对象 key、tag JSON、publish 步骤和 GC 规则。

感觉没问题 总结一下

可以，这套方案在你的约束下是成立且干净的。核心是把“强一致需求全部移出系统”，只保留对象存储最擅长的能力。

一、整体模型（核心原则）

系统可以归纳为两句话：

digest 是真相（immutable）
tag 是指针（LWW）

具体对应：

blobs / manifest / index：按 digest 存储，永不覆盖
tag：一个 JSON 指针，允许覆盖，采用 last-writer-wins
二、数据布局（最小可行）
oci/
  blobs/
    sha256/ab/abcdef...         # 所有内容（layer/config/manifest/index）
  repos/
    <repo>/
      tags/
        <tag>.json              # tag -> descriptor

tag.json：

{
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "digest": "sha256:...",
  "size": 1234,
  "updatedAt": "..."
}
三、发布流程（关键保证正确性）

必须严格两阶段：

上传所有 blobs（layer/config/manifest/index）
校验顶层 digest 已存在
最后一步覆盖写 tag.json

👉 这个顺序保证：

tag 一旦可见 → 一定是完整镜像
不会出现 pull 半成品
四、LWW 语义（你最终选择）
所有 tag 都允许覆盖
并发写：最后写入者生效
不做冲突检测
不做 CAS

影响：

✔ 系统极简（无 DB / 无锁）
✔ 不会破坏数据（因为 immutable blobs）
❗ tag 不保证稳定性

但这是可以接受的，因为：

👉 稳定性由 digest 保证，而不是 tag