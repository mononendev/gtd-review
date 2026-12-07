-- Assist sessions and the agents-VM relay.
alter table plan_launches add column kind text not null default 'plan' check (kind in ('plan','assist'));
alter table plan_launches add column todoist_task_id text;
alter table plan_launches add column discord_channel_id text;
alter table plan_launches add column relay_open boolean not null default false;
alter table plan_launches add column relay_seen_at timestamptz;
alter table plan_launches add constraint plan_launches_assist_task_check check (kind <> 'assist' or todoist_task_id is not null);
create unique index plan_launches_one_open_assist on plan_launches (todoist_task_id)
  where kind = 'assist' and (status in ('pending','launching') or relay_open);
create index plan_launches_relay_open_idx on plan_launches (id) where relay_open;

create table relay_messages (
  id bigserial primary key,
  launch_id bigint not null references plan_launches(id),
  relay_id text not null unique,
  kind text not null check (kind in ('post','ask','result','done')),
  body text not null,
  discord_message_id text,
  proposal_id bigint references proposals(id),
  answer text,
  answered_at timestamptz,
  created_at timestamptz not null default now()
);
create index relay_messages_discord_idx on relay_messages (discord_message_id) where discord_message_id is not null;

alter table proposals drop constraint proposals_kind_check;
alter table proposals add constraint proposals_kind_check check (kind in ('inbox','overdue','next_coverage','capture',
  'next_multiple','zombie','someday_list','someday_activate','someday_stale','waiting_for','notes_candidate','brain_dump',
  'link_edit','dead_link','orphan_note','assist_result'));
alter table proposals drop constraint proposals_outcome_check;
alter table proposals add constraint proposals_outcome_check check (outcome in ('noted','filed','someday','deleted',
  'done_now','kept','rescheduled','next_set','discarded','activated','resolved','followed_up','captured','skipped',
  'linked','unlinked','assisted'));
alter table proposals drop constraint proposals_review_check;
alter table proposals add constraint proposals_review_check check (kind in ('capture','assist_result') or review_id is not null);
