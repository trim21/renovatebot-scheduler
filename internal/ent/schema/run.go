package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"

	"github.com/trim21/renovatebot-scheduler/internal/ent/types"
)

// Run is one Renovate execution, including the captured log.
type Run struct {
	ent.Schema
}

func (Run) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			Comment("run id"),
		field.Int("repo_id"),
		field.String("trigger"),
		field.Int("attempt"),
		field.Time("started_at").
			GoType(types.UnixTime{}),
		field.Time("finished_at").
			Optional().
			GoType(types.UnixTime{}).
			Comment("unset while the run is still in progress"),
		field.Int("exit_code").
			Default(-1),
		field.String("error").
			Default(""),
		field.Bytes("log").
			Optional().
			Comment("captured stdout and stderr of the run"),
	}
}

func (Run) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("repo", Repo.Type).
			Ref("runs").
			Field("repo_id").
			Unique().
			Required(),
	}
}

func (Run) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("repo_id"),
		index.Fields("started_at"),
	}
}
