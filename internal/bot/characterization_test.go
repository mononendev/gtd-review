package bot

import (
	"testing"

	"github.com/mononendev/gtd-review/internal/store"
)

func TestCloseClearsPendingDiscuss(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	e.addItem("t2", "b", taskProp("B"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, customID(verbDiscuss, p.ID))
	e.bot.Wait()
	if got, _ := e.st.GetReview(t.Context(), r.ID); got.DiscussProposalID == nil || *got.DiscussProposalID != p.ID {
		t.Fatalf("discuss pointer = %v", got.DiscussProposalID)
	}
	e.click(testUser, closeID(p.ID, store.OutcomeSkipped))
	e.bot.Wait()
	if got, _ := e.st.GetReview(t.Context(), r.ID); got.DiscussProposalID != nil {
		t.Fatalf("discuss pointer survived the close: %v", *got.DiscussProposalID)
	}
	e.say(testUser, r.DiscordThreadID, "hmm", "")
	e.bot.Wait()
	if len(e.rv.reviseCalls) != 0 {
		t.Fatal("a message revised a closed item")
	}
}

func TestAdvanceStateWaitsWhilePosting(t *testing.T) {
	e := newEnv(t)
	e.addItem("t1", "a", taskProp("A"), "")
	r := e.start()
	p := e.proposals(r.ID)[0]
	e.click(testUser, closeID(p.ID, store.OutcomeKept))
	e.bot.Wait()
	if n, _ := e.st.OpenItemCount(t.Context(), r.ID); n != 0 {
		t.Fatalf("open items = %d", n)
	}

	e.bot.setPosting(r.ID, true)
	if _, _, ok := e.bot.advanceState(t.Context(), r.ID); ok {
		t.Fatal("advanceState reported ok while the review is posting")
	}
	e.bot.setPosting(r.ID, false)
	rev, open, ok := e.bot.advanceState(t.Context(), r.ID)
	if !ok || open != 0 || rev.ID != r.ID {
		t.Fatalf("advanceState after posting = %v, %d, %v", rev.ID, open, ok)
	}
}
