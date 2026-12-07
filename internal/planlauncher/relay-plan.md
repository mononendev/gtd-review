## Reaching Alex (relay for launch {{LAUNCH_ID}})

Alex may not watch this tab. These commands send messages to him through Discord. They change no project files, so they are allowed in every mode, plan mode included.

- `{{BIN}} relay post --launch {{LAUNCH_ID}} --text "..."` sends a short note (at most 1800 characters), for example "plan ready for review".
- `{{BIN}} relay ask --launch {{LAUNCH_ID}} --text "..."` sends a question and waits up to 30 minutes for Alex's answer, which it prints. Run it with a tool timeout of at least 1900 seconds. When it times out, ask in this tab.
- `{{BIN}} relay done --launch {{LAUNCH_ID}} --text "..."` says the work is finished, with a one-line summary. Run it once at the very end.
