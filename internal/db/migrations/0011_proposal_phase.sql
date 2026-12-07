-- The review phase an item was posted in, so a phase advances once its own items are closed even when an earlier
-- phase still has open items. Items with no review (captures) have no phase.
alter table proposals add column phase int check (phase >= 1);
update proposals set phase = case
    when kind = 'inbox' then 1
    when kind in ('overdue','next_coverage','next_multiple','zombie') then 2
    when kind in ('someday_list','someday_activate','someday_stale') then 3
    when kind = 'waiting_for' then 4
    when kind = 'notes_candidate' then 5
    when kind in ('link_edit','dead_link','orphan_note') then 6
    when kind = 'brain_dump' then (select r.phase from reviews r where r.id = review_id) -- the last phase of its review
  end
  where review_id is not null;
