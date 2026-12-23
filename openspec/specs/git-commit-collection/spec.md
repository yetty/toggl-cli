# git-commit-collection Specification

## Purpose
Describe how the CLI finds the user's git commits in configured repositories for a time entry's window.
## Requirements
### Requirement: Match the user as author or co-author
The CLI SHALL treat a commit as the user's when `git.user` matches its author or a `Co-authored-by:` trailer in its message. `git.user` is a git basic regular expression, as accepted by `git log --author`. The CLI passes `--basic-regexp`, so a `grep.patternType` setting in the user's gitconfig does not change how `git.user` is read.

#### Scenario: Commit authored by the user
- **WHEN** a commit in the entry window has an author name or email matching `git.user`
- **THEN** the CLI collects that commit

#### Scenario: Commit made by an agent with the user as co-author
- **WHEN** a commit in the entry window is authored by someone else and its message has a `Co-authored-by:` trailer (any letter case) matching `git.user`
- **THEN** the CLI collects that commit

#### Scenario: Commit matches both ways
- **WHEN** a commit matches `git.user` as author and through a `Co-authored-by:` trailer
- **THEN** the CLI collects that commit once

#### Scenario: Commit unrelated to the user
- **WHEN** a commit in the entry window matches `git.user` neither as author nor through a `Co-authored-by:` trailer
- **THEN** the CLI does not collect that commit

### Requirement: Collect fallback commit subjects from all repositories
When no collected commit maps to a configured Toggl project, the CLI SHALL collect git commit subjects from every configured repository: the union of `repositories` and `projects.<name>.repositories`.

#### Scenario: Matching fallback commits exist
- **WHEN** a repository in `repositories` or `projects.<name>.repositories` contains commits by `git.user` between the entry start and stop timestamps
- **THEN** the collected commit text includes the repository name and matching commit subjects, newest first

#### Scenario: Repository is listed more than once
- **WHEN** the same repository path appears in `repositories` and under a project, or under several projects
- **THEN** the CLI scans it once for the fallback

#### Scenario: Legacy repository has no matching output
- **WHEN** git returns no commit subjects for a configured repository
- **THEN** the CLI omits that repository from the collected commit sections

### Requirement: Collect project commit metadata
The CLI SHALL collect project-aware commit metadata from configured project repositories when project configuration exists.

#### Scenario: Matching project commits exist
- **WHEN** a repository under `projects.<name>.repositories` contains commits by `git.user` in the stopped entry window
- **THEN** each matching commit becomes a project commit with project name, project ID, repository name, repository path, commit subject, and committer timestamp

#### Scenario: Multiple project commits are collected
- **WHEN** multiple project commits are collected from configured projects
- **THEN** the CLI sorts them by commit time, then project name, project ID, repository name, and subject

### Requirement: Warn and skip inaccessible repositories
The CLI SHALL continue processing when a configured repository path cannot be read as a git repository.

#### Scenario: Repository path does not exist
- **WHEN** git collection reaches a configured repository path that does not exist
- **THEN** the CLI writes a warning to stderr identifying the repository and reason `path not found`
- **THEN** the CLI continues with remaining repositories

#### Scenario: Repository is scanned again in the same run
- **WHEN** a command scans the same inaccessible repository more than once, for example for several entries or through both `repositories` and `projects.<name>.repositories`
- **THEN** the CLI writes the warning for that repository only once per command run

#### Scenario: Repository is not a git repository
- **WHEN** git reports that a configured repository is not a git repository
- **THEN** the CLI writes a warning to stderr identifying the repository and reason `not a git repository`
- **THEN** the CLI continues with remaining repositories

#### Scenario: Git command fails for another reason
- **WHEN** git collection fails for a reason other than missing path or non-git repository
- **THEN** the CLI writes a warning to stderr with the git error text
- **THEN** the CLI continues with remaining repositories

### Requirement: Skip malformed git log lines
The CLI SHALL skip malformed git log output lines without failing the workflow.

#### Scenario: Git log line lacks the expected fields
- **WHEN** a git log output line cannot be split into hash, timestamp and subject fields
- **THEN** the CLI writes a warning to stderr and does not collect a commit for that line

#### Scenario: Git log timestamp cannot be parsed
- **WHEN** a git log output line has an invalid RFC3339 timestamp
- **THEN** the CLI writes a warning to stderr and does not collect a commit for that line

