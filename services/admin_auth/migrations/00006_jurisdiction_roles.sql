-- otomo:compat backward
-- otomo:compat-note new table only; the previous code never reads it and issues tokens without the jr claim, which every verifier treats as "no role in any other jurisdiction".
-- +goose Up
-- Staff roles scoped to another jurisdiction (design/48-console-federation-and-multi-host.md §5). A console
-- that federates other control planes shows their operational views to the staff it holds a role for here;
-- the role a staff member has in this control plane's own jurisdiction (staff_user.roles) says nothing about
-- any other. Each row grants one staff member one role in one member jurisdiction. Only viewer and live_ops
-- can be granted: no console administers another jurisdiction.
CREATE TABLE staff_jurisdiction_role (
    staff_id      uuid NOT NULL REFERENCES staff_user (id) ON DELETE CASCADE,
    jurisdiction  text NOT NULL CHECK (jurisdiction ~ '^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'),
    role          text NOT NULL CHECK (role IN ('viewer', 'live_ops')),
    granted_at    timestamptz NOT NULL DEFAULT now(),
    granted_by    uuid REFERENCES staff_user (id) ON DELETE SET NULL,
    PRIMARY KEY (staff_id, jurisdiction)
);

-- +goose Down
DROP TABLE staff_jurisdiction_role;
