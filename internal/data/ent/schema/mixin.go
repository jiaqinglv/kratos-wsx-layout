package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"entgo.io/ent/schema/mixin"
	"kratos-wsx-layout/internal/pkg/idgen"
	"github.com/google/uuid"
)

// IDMixin 为 schema 添加标准应用生成 UUID 主键。
type IDMixin struct {
	mixin.Schema
}

// Fields of the IDMixin.
func (IDMixin) Fields() []ent.Field {
	return []ent.Field{
		// 不指定 SchemaType：ent 会按方言映射 TypeUUID（MySQL 为 char(36)，
		// Postgres 为原生 uuid），因此 Go 侧统一使用 uuid.UUID，无需固定列类型。
		field.UUID("id", uuid.Nil).Default(newUUID).Immutable(),
	}
}

// newUUID 返回应用生成的 UUIDv7。
func newUUID() uuid.UUID {
	return idgen.NewUUID()
}

// TimeMixin 为 schema 添加标准审计时间戳。
type TimeMixin struct {
	mixin.Schema
}

// Fields 返回 TimeMixin 的字段定义。
func (TimeMixin) Fields() []ent.Field {
	return []ent.Field{
		field.Time("created_at").Immutable().Default(time.Now),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// Indexes 返回 TimeMixin 的索引定义。
func (TimeMixin) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("updated_at"),
	}
}
