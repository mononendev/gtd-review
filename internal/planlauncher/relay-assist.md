## Reaching Alex (relay for launch {{LAUNCH_ID}})

Alex may not watch this tab. Talk to him through Discord with these commands. They only send messages and change no project files, so they are allowed in every mode, plan mode included.

- `{{BIN}} relay post --launch {{LAUNCH_ID}} --text "..."` sends a short progress note (at most 1800 characters).
- `{{BIN}} relay ask --launch {{LAUNCH_ID}} --text "..."` sends a question and waits up to 30 minutes for Alex's answer, which it prints. Run it with a tool timeout of at least 1900 seconds. Put all your questions into one ask.
- An answer can list files Alex attached, with their paths under /tmp. They are deleted after about a day; if Alex should keep one, say so in your summary.
- `{{BIN}} relay result --launch {{LAUNCH_ID}} --file result.json` submits your final result. It checks the JSON and prints what is wrong; fix the file and run it again. After it succeeds, stop: Alex applies the result from Discord.

result.json:
{
  "summary": "what you found and what you recommend, plain text, at most 1500 characters; Alex reads this first",
  "note": {"path": "10-Resources/<folder>/<Title>.md", "mode": "create", "title": "<Title>", "body": "<markdown with every option: name, address, phone, link, hours, price, why it fits>"} or null,
  "comment": "a short Todoist comment for the task, at most 2000 characters" or null,
  "subtasks": ["concrete next actions for Alex, at most 10, for example: Call Dr. Lee (555-0100) to book a first visit"],
  "profile_facts": ["facts Alex told you that later sessions need, one per item, at most 10, for example: Health insurance: Aetna Choice POS II"]
}
Use mode "append" (and a short title for the new section) to add to an existing note. Notes go under 10-Resources/; profile facts never go into note.
