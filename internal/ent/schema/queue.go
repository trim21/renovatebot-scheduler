package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"

	"github.com/trim21/renovatebot-scheduler/internal/ent/types"
)

// Queue is one pending run of a repository. A repository has at most one row,
// so a burst of events collapses into a single run; the row is written before
// the run starts, which makes pending work survive a restart and lets several
// scheduler instances share one queue.
type Queue struct {
	ent.Schema
}

func (Queue) Fields() []ent.Field {
	return []ent.Field{
		field.Int("repo_id"),
		field.String("trigger"),
		field.String("sha").
			Default("").
			Comment("commit the run reports its status on, empty means the default branch head"),
		field.Time("due_at").
			GoType(types.UnixMilli{}).
			Comment("earliest time the run may start"),
		field.String("claimed_by").
			Default("").
			Comment("scheduler instance running the row, empty while pending"),
		field.Time("claimed_at").
			GoType(types.UnixMilli{}).
			Comment("last heartbeat of the claim, zero while pending"),
		field.Bool("rerun").
			Default(false).
			Comment("an event arrived while the row was claimed"),
	}
}

func (Queue) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("repo", Repo.Type).
			Ref("queue").
			Field("repo_id").
			Unique().
			Required(),
	}
}

func (Queue) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("due_at"),
	}
}
