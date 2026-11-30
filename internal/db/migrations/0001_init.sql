create table reviews (
  id bigserial primary key,
  kind text not null check (kind in ('daily','manual')),
  started_at timestamptz not null default now(),
  ended_at timestamptz,
  end_reason text check (end_reason in ('done','superseded')),
  discord_thread_id text,
  header_message_id text,
  phase int not null default 1 check (phase in (1,2)),
  discuss_proposal_id bigint,
  nudged_at timestamptz
);
create unique index reviews_one_open on reviews ((true)) where ended_at is null;
create table proposals (
  id bigserial primary key,
  review_id bigint not null references reviews(id),
  kind text not null check (kind in ('inbox','overdue','next_coverage')),
  todoist_task_id text,
  todoist_project_id text,
  raw_content text not null default '',
  fingerprint text,
  proposal jsonb,
  problem text,
  status text not null default 'proposed' check (status in ('proposed','applying','applied','stale','gone','failed','superseded')),
  outcome text check (outcome in ('noted','filed','someday','deleted','done_now','kept','rescheduled','next_set')),
  discord_message_id text,
  task_added_at timestamptz,
  created_at timestamptz not null default now(),
  updated_at timestamptz not null default now()
);
alter table reviews add foreign key (discuss_proposal_id) references proposals(id);
create table apply_steps (
  id bigserial primary key,
  proposal_id bigint not null references proposals(id),
  seq int not null,
  step text not null,
  status text not null check (status in ('ok','failed','dry_run')),
  error text,
  task_fingerprint_after text,
  at timestamptz not null default now(),
  unique (proposal_id, seq)
);
create table turns (
  id bigserial primary key,
  proposal_id bigint not null references proposals(id),
  role text not null check (role in ('user','assistant')),
  content text not null,
  at timestamptz not null default now()
);
