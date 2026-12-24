package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/field"
)

// Session is a signed-in browser session together with the OAuth token that
// lets the server act on behalf of its user. Sessions are persisted so a
// restart does not force every user to sign in again.
type Session struct {
	ent.Schema
}

func (Session) Fields() []ent.Field {
	return []ent.Field{
		field.String("id").
			Comment("session id, the value of the sid cookie"),
		field.String("login"),
		field.String("csrf_token"),
		field.Time("expires_at"),
		field.String("access_token"),
		field.String("refresh_token"),
		field.Time("token_expiry").
			Comment("zero when the token does not expire"),
	}
}
