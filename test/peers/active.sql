DELETE FROM workflow_instance WHERE tenant_id = :'tenant' AND workflow_id = :'workflow';

INSERT INTO workflow_instance (id, tenant_id, workflow_id, workflow_version_id, business_key, subject_id,
                               temporal_workflow_id, status, current_node_keys, task_queue, started_by_user_id)
SELECT gen_random_uuid(), :'tenant', :'workflow', gen_random_uuid(), 'scenario', 'scenario',
       'scenario-' || :'workflow', 'RUNNING', '{}', 'wf-queue-default', '018f2d3c-0000-7000-8000-0000000000a1'
WHERE :'active' = 'yes';
