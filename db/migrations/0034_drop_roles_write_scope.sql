-- Only an admin token changes a role.
--
-- roles:write (0.8.2) let a token edit an existing role, all but the two fields
-- that name installation credentials. That was not a boundary: a role also names
-- the plugins, the image and the MCP servers an agent runs with, so an editor
-- could have the role's existing secrets read by code of their own choosing.
--
-- A token that carried it keeps the half that was harmless, reading, which the
-- scope implied. Nothing is revoked: the same token usually carries runs:write
-- as well, and whatever uses it is not at fault.

-- +goose Up
UPDATE api_tokens
   SET scopes = CASE WHEN 'roles:read' = ANY(scopes)
                     THEN array_remove(scopes, 'roles:write')
                     ELSE array_replace(scopes, 'roles:write', 'roles:read') END
 WHERE 'roles:write' = ANY(scopes);

-- +goose Down
-- Which tokens had it is not recorded, and handing it back by guess would widen
-- them. An admin mints a new one.
SELECT 1;
