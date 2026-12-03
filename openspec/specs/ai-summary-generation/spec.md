# ai-summary-generation Specification

## Purpose
TBD - created by archiving change document-current-cli-functionality. Update Purpose after archive.
## Requirements
### Requirement: Build summary prompt text from commits and worklog
The CLI SHALL build prompt text from non-empty git commit sections and non-empty worklog content.

#### Scenario: Commits and worklog are both present
- **WHEN** collected commits and worklog content are both non-empty
- **THEN** the prompt text contains a `Git commits:` section and a `Work log:` section separated by a blank line

#### Scenario: Only worklog is present
- **WHEN** no commits are collected and the worklog is non-empty
- **THEN** the prompt text omits the `Git commits:` section and includes a `Work log:` section

#### Scenario: No commits or worklog are present
- **WHEN** collected commits are empty and worklog content is blank
- **THEN** the prompt text is empty

### Requirement: Request one-line Claude summaries
The CLI SHALL run the Claude Code CLI non-interactively (`claude --print`) to derive a Toggl description when prompt text is non-empty. The invocation SHALL disable tools, MCP servers, setting sources, and session persistence, pass the prompt on stdin, run outside any project directory, and time out after two minutes.

#### Scenario: Claude summary succeeds
- **WHEN** prompt text is non-empty and the `claude` process exits successfully with non-blank output
- **THEN** the CLI uses the trimmed output as the description

#### Scenario: Claude CLI fails
- **WHEN** the `claude` process cannot be started, exits non-zero, or times out
- **THEN** the CLI treats summary generation as failed and offers manual entry

#### Scenario: Claude returns empty output
- **WHEN** the `claude` process exits successfully but prints only whitespace
- **THEN** the CLI treats summary generation as failed and offers manual entry

### Requirement: Use constrained summary instructions
The Claude invocation SHALL pass a system prompt asking for one readable Toggl description line of at most 280 characters that names the one to three highest-impact outcomes.

#### Scenario: Claude CLI is invoked
- **WHEN** the CLI runs `claude` to summarize work
- **THEN** the invocation includes the configured model (default `haiku`) and a `--system-prompt` containing the summary constraints

### Requirement: Fall back to manual descriptions
The CLI SHALL prompt the user for a manual description when no prompt text is available or Claude summarization fails.

#### Scenario: No prompt text exists
- **WHEN** no commits and no worklog entries are found
- **THEN** the CLI does not run Claude
- **THEN** the CLI prompts `No commits or work log entries found. Enter description manually (or press Enter to skip): `

#### Scenario: AI summarization fails
- **WHEN** prompt text exists but Claude summarization returns an error
- **THEN** the CLI prints the error and collected data
- **THEN** the CLI prompts `AI summarization failed. Enter description manually (or press Enter to skip): `

#### Scenario: Manual description is empty
- **WHEN** the user presses Enter without typing a manual description
- **THEN** the CLI prints `Skipped description.` and treats the description as empty

