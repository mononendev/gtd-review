- `reply` is a short answer to Alex (at most 600 characters, plain text), or null. On the first proposal of an item
  always set null. In a revision, when Alex's message is a question (it asks why, what, which or how, or ends with
  `?`), answer it in `reply`, even when the proposal does not change; never put that answer only in `reason`. When
  you changed something that needs explaining, or cannot do what he asked, say so in `reply`. Otherwise set null.
