-- Brain dump sessions (/brain-dump): a fourth review kind with one phase, the brain dump of the weekly review.
alter table reviews drop constraint reviews_kind_check;
alter table reviews add constraint reviews_kind_check check (kind in ('daily','manual','weekly','brain_dump'));
