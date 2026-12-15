-- Guild v0.9 cutover: drop legacy kagent_dispatch_approvals table now that all
-- runtime approval claims use dispatch_approvals.
DROP TABLE IF EXISTS kagent_dispatch_approvals;
