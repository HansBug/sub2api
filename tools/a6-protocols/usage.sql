SELECT json_build_object(
  'usage', coalesce((SELECT json_agg(row_to_json(u) ORDER BY id) FROM (
    SELECT id, request_id, user_id, api_key_id, group_id, account_id, model, stream,
           inbound_endpoint, upstream_endpoint, input_tokens, output_tokens, cache_read_tokens,
           cache_creation_tokens, actual_cost::text
    FROM usage_logs
  ) u), '[]'::json),
  'balances', (SELECT json_object_agg(id, balance::text) FROM users WHERE role='user'),
  'dedup', coalesce((SELECT json_agg(json_build_array(request_id, api_key_id)) FROM usage_billing_dedup), '[]'::json)
);
