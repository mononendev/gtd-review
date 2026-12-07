package bot

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/mononendev/gtd-review/internal/planlauncher"
)

const (
	optFile = "file"
	// maxUploadFiles is how many attachments one reply or command may send to a session.
	maxUploadFiles = planlauncher.MaxLaunchFiles
)

// httpClient is the client that downloads attachments; tests replace it.
func (b *Bot) httpClient() *http.Client {
	if b.http != nil {
		return b.http
	}
	return http.DefaultClient
}

// fetchAttachment downloads a Discord attachment. It refuses one over planlauncher.MaxFileBytes before any download.
func (b *Bot) fetchAttachment(ctx context.Context, a *discordgo.MessageAttachment) ([]byte, error) {
	if a.Size > planlauncher.MaxFileBytes {
		return nil, fmt.Errorf("%s is larger than 25 MB", a.Filename)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", a.Filename, err)
	}
	resp, err := b.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.Filename, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", a.Filename, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, planlauncher.MaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", a.Filename, err)
	}
	if len(data) > planlauncher.MaxFileBytes {
		return nil, fmt.Errorf("%s is larger than 25 MB", a.Filename)
	}
	return data, nil
}

// uploadFiles sends the attachments to the agents VM and returns their paths there, in order.
func (b *Bot) uploadFiles(ctx context.Context, atts []*discordgo.MessageAttachment) ([]string, error) {
	if len(atts) > maxUploadFiles {
		return nil, fmt.Errorf("at most %d files", maxUploadFiles)
	}
	paths := make([]string, 0, len(atts))
	for _, a := range atts {
		data, err := b.fetchAttachment(ctx, a)
		if err != nil {
			return nil, err
		}
		p, err := b.cfg.Planner.PutFile(ctx, a.Filename, data)
		if err != nil {
			return nil, fmt.Errorf("send %s: %w", a.Filename, err)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// withFiles appends the paths of uploaded files to an answer text.
func withFiles(text string, paths []string) string {
	if len(paths) == 0 {
		return text
	}
	var sb strings.Builder
	sb.WriteString(text)
	if text != "" {
		sb.WriteString("\n\n")
	}
	sb.WriteString("Files from Alex:")
	for _, p := range paths {
		sb.WriteString("\n- " + p)
	}
	return sb.String()
}

// commandFiles uploads the file option of /assist or /plan, if the command has one.
func (b *Bot) commandFiles(ctx context.Context, i *discordgo.Interaction) ([]string, error) {
	data := i.ApplicationCommandData()
	var atts []*discordgo.MessageAttachment
	for _, o := range data.Options {
		if o.Name != optFile {
			continue
		}
		id, _ := o.Value.(string)
		var a *discordgo.MessageAttachment
		if data.Resolved != nil {
			a = data.Resolved.Attachments[id]
		}
		if a == nil {
			return nil, fmt.Errorf("attachment %q was not sent with the command", id)
		}
		atts = append(atts, a)
	}
	return b.uploadFiles(ctx, atts)
}
