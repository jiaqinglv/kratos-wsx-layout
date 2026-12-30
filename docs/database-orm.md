# 数据层 ORM 选型

本模板默认使用 [Ent](https://entgo.io)，并通过 `internal/pkg/database/ent`
（包名 `entdb`）统一封装连接、受管原生 SQL、分页与事务能力；AIP 过滤/排序由
service 转译为 `biz` 的存储无关过滤树与排序字段，再在 data 层映射为 Ent
predicate/order，不再直接依赖 `aip-go/ents`。本文记录选型依据，避免后续替换
ORM 时重复讨论，或在同一批表上混用多个 ORM。

## 结论

| 场景 | 建议 |
|---|---|
| 当前模板、类型安全优先、关系/约束较多、需要长期演进 | 保留 Ent |
| 团队以快速 CRUD 为主、复杂关系少、需要动态查询 | 可评估 GORM v2 |
| 已有 XORM 存量系统或团队已有 XORM 经验 | 可继续 XORM |
| 极致性能、查询稳定且团队熟悉 SQL | 使用原生 SQL、sqlx 或 sqlc，而不是继续在 ORM 间比较 |

对本仓库的建议是**保留 Ent**。当前 `internal/data` 已依赖 Ent 的生成客户端、
Schema 定义以及 `internal/pkg/database/ent` 封装；更换 GORM 或 XORM 需要重写
仓库实现、过滤/排序转换、测试和 SQLite/PostgreSQL 兼容逻辑，收益通常小于
迁移成本。独立数据库库中的 GORM 封装未迁入本模板；TDengine/IoTDB/InfluxDB
封装已迁入 `internal/pkg/database/`，作为独立时序能力使用，不参与同一批表的
关系型写入。

## 维护性对比

| 维度 | Ent | GORM v2 | XORM |
|---|---|---|---|
| 类型安全 | Schema/客户端生成，字段和关系可在编译期检查 | 主要依赖字符串和运行时错误 | 反射与字符串条件较多，编译期保护较弱 |
| 学习成本 | 较高，需要理解 Schema、生成代码、Client、Edge | 较低，链式 API 和插件生态成熟 | 较低，API 简单 |
| 生成代码 | 生成 `ent/` 目录，代码量较大 | 无强制生成步骤 | 无强制生成步骤 |
| 复杂关系 | 一等公民，适合关系模型和级联查询 | 关联可用，但复杂关联/隐藏 Hook 容易失控 | 支持关联，但生态和资料相对少 |
| 动态查询 | 支持，但复杂报表仍应使用原生 SQL | 最灵活 | 灵活，但维护资源较少 |
| 迁移 | Schema as Code，可接 Atlas 等生成迁移 | AutoMigrate 方便，生产仍建议人工 SQL | 支持同步/迁移，但生产约束能力较弱 |
| 本仓库适配 | 已完整接入 AIP 与分层仓库接口 | 需要重写 data 层并调整 AIP 转换 | 迁移成本类似 GORM，收益不明显 |

## 性能说明

不存在跨项目通用的“ORM 性能排名”。实际耗时通常由索引、SQL 写法、连接池、
结果集大小、N+1、网络往返和事务边界决定；ORM 之间的差距往往小于数据库本身
的差距。

实践建议：

1. 先用真实数据量和查询基准（`go test -bench`）比较候选方案，不要只看社区
   微基准。
2. 简单单行 CRUD 中三者差距通常较小；批量读取和复杂关系查询更依赖生成 SQL
   的质量与结果扫描方式。
3. 大结果集、报表、导出等场景优先使用原生 SQL、sqlx 或 sqlc，避免让 ORM
   承担不适合的职责。
4. 无论选择哪个 ORM，都应为高频查询补充索引、限制分页大小、避免 N+1；这些
   优化的收益通常高于更换 ORM。

## 迁移与边界约定

- **禁止双 ORM 写同一批表**。Ent、GORM、XORM 不应在同一资源上同时承担写入
  与迁移职责；否则 Hook、软删除、时间戳、事务和错误映射会不一致。
- 如需在局部引入 GORM/XORM，优先限定在新的独立资源或只读报表路径，并通过
  `biz` 仓库接口隔离，不让上层感知 ORM 差异。
- 复杂查询可以在现有 Ent 仓库内部使用原生 SQL（`Data.DB()` 或
  `Data.Database().QuerySql/SelectByPage`），但仍需经过 `data` 层转换为 DO、
  映射驱动错误，不能把 SQL 泄漏到 `service`/`biz`。事务可通过
  `Data.WithTx(ctx, func(ctx, tx *Data) error)` 绑定仓库操作。
- 模板不提供 migrations 工具；数据库结构与数据变更由人工执行 SQL 维护，ORM
  的 AutoMigrate 不应作为生产迁移方案。
