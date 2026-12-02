{kind}

{email_thread}

Repos configured in StackBoard (a "task" item names its repo from these, or null):
{repos}

What does this email thread ask of ME? Reply with JSON {"items": [...]} — each item {"kind": "task"|"review_pr"|"reply"|"other", "title": "<one imperative line>", "detail": "<enough to act on without the thread: what, where, why, who asked, the document or PR link if there is one; for a reply, what they asked and what an answer has to cover — this is CONTEXT for whoever acts, never the message itself>", "pr_url": "<the PR's url for review_pr, else null>", "repo": "<a configured repo's name, else null>", "message": <the [n] of the ONE message that asks this, as numbered in the thread above — null if no single message does>}. "task" = something to build or change in a repo; "review_pr" = a PR I was asked to look at; "reply" = a comment, question or message I owe an answer to and have not answered; "other" = something only I can do by hand (sign, approve, fill in, attend). Only what is mine to do — not what others said they would do, not what was merely announced, nothing already answered later in the thread. My own messages are marked "(you)": a request a later message of mine already answers is settled, not owed. Usually {"items": []}. Reply with only the JSON object.