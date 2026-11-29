package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/dialect/entsql"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"

	"github.com/trim21/renovatebot-scheduler/internal/ent/types"
)

// Repo is a repository whose webhook this service manages and whose events
// trigger Renovate.
type Repo struct {
	ent.Schema
}

func (Repo) Fields() []ent.Field {
	return []ent.Field{
		field.String("full_name").
			Unique().
			Comment("owner/repo"),
		field.String("default_branch"),
		field.Int64("hook_id"),
		field.String("hook_token").
			Unique(),
		field.String("enabled_by"),
		field.Time("enabled_at").
			GoType(types.UnixTime{}),
		field.Bool("enabled").
			Default(true).
			Comment("disabled repositories keep their run history"),
	}
}

func (Repo) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("runs", Run.Type).
			Annotations(entsql.OnDelete(entsql.Cascade)),
		edge.To("queue", Queue.Type).
			Unique().
			Annotations(entsql.OnDelete(entsql.Cascade)),
	}
}
