# summary-repair Specification

## Purpose
Describe the `repair-summaries` workflow that replaces known bad AI placeholder descriptions on existing Toggl entries.
## Requirements
### Requirement: Require repair date range flags
The CLI SHALL provide a `repair-summaries` command that requires `--start` and `--end` flags.

#### Scenario: Start or end flag is missing
- **WHEN** the user runs `toggl repair-summaries` without either required date range flag
- **THEN** the command returns an error stating `--start and --end are required`

### Requirement: Fetch entries in the repair date range
The repair workflow SHALL list Toggl time entries between the provided start and end date strings.

#### Scenario: Repair range is provided
- **WHEN** the user runs `toggl repair-summaries --start <start> --end <end>`
- **THEN** the CLI sends a `GET` request to `me/time_entries` with `start_date` and `end_date` query parameters containing the provided values

### Requirement: Identify known bad placeholder summaries
The repair workflow SHALL consider entries repairable only when their descriptions match known bad AI placeholder responses.

#### Scenario: Entry has primary known bad summary
- **WHEN** a listed entry description is `Sure! Please provide the details of your commits so I can generate a concise summary for you.`
- **THEN** the repair workflow attempts to repair that entry

#### Scenario: Entry has alternate known bad summary
- **WHEN** a listed entry description is `Sure! Please provide the details of your commits so I can generate a summary for your Toggl time entry.`
- **THEN** the repair workflow attempts to repair that entry

#### Scenario: Entry does not have a known bad summary
- **WHEN** a listed entry description does not match a known bad placeholder response
- **THEN** the repair workflow leaves that entry unchanged

### Requirement: Repair bad summaries using stop's commit collection
For each repairable entry, the CLI SHALL print the entry header `Entry <id> (<start> - <stop>, project <project id>)` (or `no project`), collect commits and obtain a description in the same way as `toggl stop`, and save it when one is available.

#### Scenario: Entry already has a project
- **WHEN** a repairable entry has a `project_id`
- **THEN** the CLI keeps its project, start and stop unchanged and does not split it or create entries
- **AND** the CLI obtains one description from the commits in every configured repository and saves it as that entry's description

#### Scenario: Commits map to configured projects
- **WHEN** a repairable entry has no `project_id` and the user's commits in the entry window come from repositories under `projects.<name>.repositories` with a project ID
- **THEN** the CLI splits the entry by project the way `toggl stop` does and saves one generated description per split
- **AND** the CLI prints `Repaired entry <id>. Split into:` followed by one line per written entry: `- entry <entry id> | <project name> (project <project id>) | <start> -> <stop> | <duration>`

#### Scenario: Creating a split entry fails
- **WHEN** creating one of the new split entries fails
- **THEN** the command returns an error and the original entry keeps its description, project, start and stop, so a later run finds it again

#### Scenario: Entry is repaired without a split
- **WHEN** a repairable entry's description is saved without a project split
- **THEN** the CLI prints `Repaired entry <id>.`

#### Scenario: Repair summary is generated
- **WHEN** no collected commit maps to a configured project, commits exist in any configured repository, and Claude returns a non-empty summary
- **THEN** the CLI updates that entry description with the generated summary

#### Scenario: Manual repair summary is provided
- **WHEN** a repairable entry has no prompt text or Claude summarization fails and the user provides manual text
- **THEN** the CLI updates that entry description with the manual text

#### Scenario: Repair description is skipped
- **WHEN** a repairable entry cannot obtain a non-empty generated or manual description
- **THEN** the CLI prints `Skipped entry <id>.` and leaves that entry unchanged

### Requirement: Report repair count
The repair workflow SHALL print the number of entries successfully repaired.

#### Scenario: Repair command completes
- **WHEN** the repair workflow finishes scanning all returned entries
- **THEN** the CLI prints `Repaired <count> entries.`

