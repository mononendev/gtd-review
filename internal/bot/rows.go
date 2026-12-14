package bot

import (
	"context"
	"encoding/json"

	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// taskRow is the store row of a review item about one Todoist task; info is its display data (the proposal column)
// and lineage the tree around the task. The fingerprint is the task's now, so a later change makes the row stale.
func taskRow(reviewID int64, kind string, t todoist.Task, lineage todoist.Lineage, info json.RawMessage) store.Proposal {
	row := store.Proposal{
		ReviewID: reviewID, Kind: kind, TodoistTaskID: t.ID, TodoistProjectID: t.ProjectID,
		RawContent: t.Content, TaskTree: treeJSON(lineage), Fingerprint: todoist.Fingerprint(t), Proposal: info,
	}
	if !t.AddedAt.IsZero() {
		added := t.AddedAt
		row.TaskAddedAt = &added
	}
	return row
}

// postTaskRow stores and posts a taskRow whose display data is info. closed is true when the review ended meanwhile.
func (b *Bot) postTaskRow(ctx context.Context, rev store.Review, kind string, t todoist.Task, lineage todoist.Lineage, info any) (closed bool, err error) {
	raw, err := json.Marshal(info)
	if err != nil {
		return false, err
	}
	return b.insertAndPost(ctx, rev.DiscordThreadID, taskRow(rev.ID, kind, t, lineage, raw))
}
