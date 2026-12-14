-- Chat plans: the bot's answer to a reply on a review item and the actions it proposes.
create table chat_plans (
  id bigserial primary key,
  proposal_id bigint not null references proposals(id),
  user_message text not null,
  reply text not null,
  body text not null,
  actions jsonb not null default '[]',
  task_fingerprints jsonb not null default '{}',
  status text not null check (status in ('answered','pending','running','done','failed','cancelled','superseded')),
  discord_message_id text,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);
create index chat_plans_proposal_idx on chat_plans (proposal_id, id);
create index chat_plans_discord_idx on chat_plans (discord_message_id) where discord_message_id is not null;

alter table proposals drop constraint proposals_outcome_check;
alter table proposals add constraint proposals_outcome_check check (outcome in ('noted','filed','someday','deleted',
  'done_now','kept','rescheduled','next_set','discarded','activated','resolved','followed_up','captured','skipped',
  'linked','unlinked','assisted','actioned'));
