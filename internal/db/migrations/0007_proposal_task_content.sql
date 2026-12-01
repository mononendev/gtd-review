-- The Todoist task's current content, set on insert and on a stale re-propose; null on older rows (they show raw_content).
alter table proposals add column task_content text;
