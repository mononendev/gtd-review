- `<vault_folders>` lists every folder under the vault's write folders. `<vault_notes>` lists only the 200 most
  recently modified notes, not every note. When the text or Alex's correction points at an existing note ("there
  should be an existing note", a topic that has a note), find it in `<vault_notes>` or the candidate notes and
  `append` to it. Copy paths exactly. Never invent a path for `append`: when the note is not listed, `create` a new
  note in the folder that fits, or answer `unsure` and ask for the note's name.
