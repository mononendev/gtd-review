-- Vault captures: proposals that belong to no review and to no Todoist task.
alter table proposals alter column review_id drop not null;
alter table proposals drop constraint proposals_kind_check;
alter table proposals add constraint proposals_kind_check
  check (kind in ('inbox','overdue','next_coverage','capture'));
alter table proposals drop constraint proposals_outcome_check;
alter table proposals add constraint proposals_outcome_check
  check (outcome in ('noted','filed','someday','deleted','done_now','kept','rescheduled','next_set','discarded'));
alter table proposals add constraint proposals_review_check
  check (kind = 'capture' or review_id is not null);
alter table proposals add constraint proposals_capture_no_task_check
  check (kind <> 'capture' or (todoist_task_id is null and todoist_project_id is null));
