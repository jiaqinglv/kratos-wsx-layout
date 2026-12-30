package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Todo 定义 Todo 实体的 schema。
//
// 模板只使用 Ent 维护该实体的查询与写入边界；不要为同一张表新增 GORM/XORM
// schema 或自动迁移。数据库 DDL 仍由人工执行 SQL 维护。
type Todo struct {
	ent.Schema
}

// Mixin 返回 Todo 的 Mixin。
func (Todo) Mixin() []ent.Mixin {
	return []ent.Mixin{
		IDMixin{},
		TimeMixin{},
	}
}

// Fields 返回 Todo 的字段定义。
func (Todo) Fields() []ent.Field {
	return []ent.Field{
		field.String("title").Default("").MaxLen(200),
		field.String("content").Default("").MaxLen(4000),
		field.Bool("completed").Default(false),
		// status 标记行生命周期：删除操作将其改为 deleted 而不是删除行，因此
		// 所有读取都会过滤 active。以 int32 存储，状态常量与领域状态之间的映射
		// 由 data 层负责，避免 schema 包依赖 biz。
		field.Int32("status").Default(1),
	}
}

// Indexes 返回 Todo 的索引定义。
func (Todo) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("status"),
	}
}
