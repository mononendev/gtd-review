package bot

import (
	"context"
	"fmt"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/apply"
	"github.com/mononendev/gtd-review/internal/review"
	"github.com/mononendev/gtd-review/internal/store"
	"github.com/mononendev/gtd-review/internal/todoist"
)

// kindView is everything the bot needs to know about one proposal kind. Each kind registers its view in the init of
// the file that owns it.
type kindView struct {
	text    func(b *Bot, p store.Proposal) string
	buttons func(b *Bot, p store.Proposal, o buttonOpts) []discordgo.MessageComponent
	// restale shows the row again after its task changed in Todoist.
	restale func(b *Bot, ctx context.Context, rev store.Review, old store.Proposal, res apply.Result) error
	// item builds the proposer input for a task; nil: replies and Discuss are refused.
	item func(b *Bot, ctx context.Context, t todoist.Task) (review.Item, error)
	// chat describes what a reply on the item may act on; nil: the kind takes no chat (only Inbox-style items, which
	// revise, and captures).
	chat func(b *Bot, p store.Proposal) (chatScope, error)
	// proposal marks rows whose JSON is a proposer.Proposal (parseProposal decodes it).
	proposal bool
	// taskLaunch marks review items about one Todoist task that offer Plan and Assist on it (taskLaunchRow).
	taskLaunch bool
	// left is the line under an open item when the review ends by Done.
	left string
	// retryRequest, when non-nil, fills a Retry request from the row (verbRetry's handler calls it after it parses
	// the kind and the date).
	retryRequest func(p store.Proposal, req *apply.Request)
}

// chatScope is what a reply on an item may act on.
type chatScope struct {
	about       string   // one sentence for the model: what the review asks about this kind of item
	taskIDs     []string // tasks actions may touch; the row's own task first when it has one
	ops         []string // allowed proposer.ChatOp* values
	noteOptions []string // note paths relink / link_from may name
}

// leftAsItIs is the line under an item that Done leaves as it is.
const leftAsItIs = "_left as it is_"

var kinds = map[string]kindView{}

// registerKind adds the view of a proposal kind; a duplicate is a programming error.
func registerKind(kind string, v kindView) {
	if v.item == nil && v.chat == nil && kind != store.ProposalCapture {
		panic("bot: proposal kind " + kind + " takes no replies")
	}
	if _, dup := kinds[kind]; dup {
		panic("bot: duplicate proposal kind " + kind)
	}
	kinds[kind] = v
}

// viewOf returns the view of a proposal kind; "" is an Inbox row from before kinds existed.
func viewOf(kind string) kindView {
	v, ok := kinds[kind]
	if !ok {
		panic(fmt.Sprintf("bot: unregistered proposal kind %s", kind))
	}
	return v
}
