-- Files that Alex sent to a launch, as paths on the agents VM.
alter table plan_launches add column files text[] not null default '{}';
