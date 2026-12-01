-- Weekly review phase 6 (Vault links): seven phases, the link proposal kinds and their outcomes.
alter table reviews drop constraint reviews_phase_check;
alter table reviews add constraint reviews_phase_check check (phase between 1 and 7);
-- An open weekly review in brain dump stays in brain dump, which is now phase 7.
update reviews set phase = 7 where kind = 'weekly' and phase = 6 and ended_at is null;
alter table proposals drop constraint proposals_kind_check;
alter table proposals add constraint proposals_kind_check check (kind in ('inbox','overdue','next_coverage','capture',
  'next_multiple','zombie','someday_list','someday_activate','someday_stale','waiting_for','notes_candidate','brain_dump',
  'link_edit','dead_link','orphan_note'));
alter table proposals drop constraint proposals_outcome_check;
alter table proposals add constraint proposals_outcome_check check (outcome in ('noted','filed','someday','deleted',
  'done_now','kept','rescheduled','next_set','discarded','activated','resolved','followed_up','captured','skipped',
  'linked','unlinked'));
