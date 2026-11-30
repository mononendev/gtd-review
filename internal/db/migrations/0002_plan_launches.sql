create table plan_launches (
  id bigserial primary key,
  proposal_id bigint references proposals(id),
  review_id bigint references reviews(id),
  request text not null,
  dir text,
  status text not null default 'pending' check (status in ('pending','launching','launched','failed')),
  error text,
  tern_session text,
  tern_tab_number int,
  discord_message_id text,
  created_at timestamptz not null default now(),
  launched_at timestamptz
);
