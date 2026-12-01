-- Weekly review: a third review kind, six phases, and the proposal kinds and outcomes of phases 2-6.
alter table reviews drop constraint reviews_kind_check;
alter table reviews add constraint reviews_kind_check check (kind in ('daily','manual','weekly'));
alter table reviews drop constraint reviews_phase_check;
alter table reviews add constraint reviews_phase_check check (phase between 1 and 6);
alter table proposals drop constraint proposals_kind_check;
alter table proposals add constraint proposals_kind_check check (kind in ('inbox','overdue','next_coverage','capture',
  'next_multiple','zombie','someday_list','someday_activate','someday_stale','waiting_for','notes_candidate','brain_dump'));
alter table proposals drop constraint proposals_outcome_check;
alter table proposals add constraint proposals_outcome_check check (outcome in ('noted','filed','someday','deleted',
  'done_now','kept','rescheduled','next_set','discarded','activated','resolved','followed_up','captured','skipped'));
