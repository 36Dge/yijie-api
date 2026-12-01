SELECT json_build_object(
  'source_identity_digest', encode(sha256(convert_to(concat_ws('/','yijie-demo-ledger-v1',
    (SELECT system_identifier::text FROM pg_control_system()),current_database(),a.scope::text),'UTF8')),'hex'),
  'balance_hundredths', a.balance, 'revision', a.revision,
  'posting_count', p.n, 'posting_sum_hundredths', p.total, 'first_revision', p.first_rev,
  'last_revision', p.last_rev, 'opening_grants', p.grants,
  'posting_digest', p.digest,
  'accounting_facts_digest', facts.digest,
  'turns', (SELECT count(*) FROM demo_credit_turns WHERE scope=a.scope),
  'operations', (SELECT count(*) FROM demo_credit_operations WHERE scope=a.scope),
  'operations_without_receipt', (SELECT count(*) FROM demo_credit_operations WHERE scope=a.scope AND receipt IS NULL),
  'receipts', (SELECT count(*) FROM demo_credit_receipts WHERE scope=a.scope),
  'child_allocations', (SELECT count(*) FROM demo_credit_child_allocations WHERE scope=a.scope),
  'command_links', (SELECT count(*) FROM demo_credit_command_links WHERE scope=a.scope)
)
FROM demo_credit_accounts a
CROSS JOIN LATERAL (
  SELECT count(*) AS n, sum(delta) AS total, min(revision) AS first_rev, max(revision) AS last_rev,
         count(*) FILTER (WHERE posting_key='initial_grant' AND revision=1) AS grants,
         encode(sha256(convert_to(string_agg(json_build_array(revision,posting_key,delta)::text,
                                             chr(10) ORDER BY revision),'UTF8')), 'hex') AS digest
  FROM demo_credit_postings WHERE scope=a.scope
) p
CROSS JOIN LATERAL (
  SELECT encode(sha256(convert_to(coalesce(string_agg(tag||':'||row_hash,chr(10) ORDER BY tag COLLATE "C",row_hash COLLATE "C"),''),'UTF8')),'hex') digest
  FROM (
    SELECT tag,encode(sha256(convert_to((body-'scope')::text,'UTF8')),'hex') row_hash FROM (
      SELECT 'turn' tag,to_jsonb(t) body FROM demo_credit_turns t WHERE t.scope=a.scope
      UNION ALL SELECT 'operation',to_jsonb(o) FROM demo_credit_operations o WHERE o.scope=a.scope
      UNION ALL SELECT 'receipt',to_jsonb(r) FROM demo_credit_receipts r WHERE r.scope=a.scope
      UNION ALL SELECT 'line',to_jsonb(l) FROM demo_credit_lines l WHERE l.scope=a.scope
      UNION ALL SELECT 'allocation',to_jsonb(c) FROM demo_credit_child_allocations c WHERE c.scope=a.scope
      UNION ALL SELECT 'link',to_jsonb(k) FROM demo_credit_command_links k WHERE k.scope=a.scope
    ) source_facts
  ) hashed
) facts
WHERE a.scope=$1::uuid AND a.owner_id='12500000-0000-4000-8000-000000000001'
  AND a.tenant_id='12500000-0000-4000-8000-100000000001';
