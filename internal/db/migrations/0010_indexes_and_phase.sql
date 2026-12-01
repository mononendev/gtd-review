-- Indexes for the per-review and per-message lookups, and a phase column the bot owns: the database only keeps phase >= 1.
create index proposals_review_status_idx on proposals (review_id, status);
create index proposals_discord_message_idx on proposals (discord_message_id) where discord_message_id is not null;
create index turns_proposal_idx on turns (proposal_id, id);
alter table reviews drop constraint reviews_phase_check;
alter table reviews add constraint reviews_phase_check check (phase >= 1);
