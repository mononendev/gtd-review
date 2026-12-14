-- The tree around the row's task at post time (open ancestors and subtasks); null when it has neither, and on older rows.
alter table proposals add column task_tree jsonb;
