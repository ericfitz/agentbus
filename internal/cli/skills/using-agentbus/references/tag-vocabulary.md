# Agentbus tag vocabulary

Reuse these before inventing a tag, and never invent a synonym
(`deployment`, not `deploy`). Dimensions are keyed; triage tags stay
flat. `register` returns the repository's own additions in `repo_tags`.
A repository adds tags by listing them under `tags` in
`.local/agentbus.json` (`"tags": ["repo:tmi", "repo:tmi-ux"]`); entries
that are not valid tags come back in `ignored_tags` for you to fix.

- Activity: `deployment` `release` `migration` `ci` `rollback` `infra`
- Lifecycle: `started` `succeeded` `failed`
- Attention: `blocked` `needs-human` `breaking`
- Change: `change` with `area:api-schema` `area:db-schema` `area:config`
  `area:dependency`
- Coordination: `handoff` `review` `maintenance` `upgrade`
- Environment: `env:prod` `env:staging` `env:dev` `env:local`
- Memory kind: `kind:gotcha` `kind:workaround` `kind:howto`
- Area: `area:aws` `area:terraform` `area:go` `area:node` `area:docker`
  `area:gh` `area:macos`
- Repository: `repo:<name>`, on channels several repositories share

Messages from before this vocabulary carry the flat forms (`prod`, `tmi`,
`aws`), so a search over history names both: `["env:prod", "prod"]`.
