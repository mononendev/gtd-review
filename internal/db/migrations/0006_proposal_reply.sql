-- Proposals gained a required nullable "reply" key; stored proposals follow the same strict contract.
update proposals set proposal = proposal || '{"reply": null}'::jsonb
 where kind in ('inbox','capture') and proposal is not null and jsonb_typeof(proposal) = 'object' and not proposal ? 'reply';
