{kind}

{slack_conversation}

Repos configured in StackBoard (a "task" item names its repo from these, or null):
{repos}

What does this conversation ask of ME? Reply with JSON {"items": [...]} — each item {"kind": "task"|"review_pr"|"reply"|"other", "title": "<one imperative line>", "detail": "<enough to act on without the thread: what, where, why, who asked — for a reply, what they asked and what an answer has to cover; this is CONTEXT for whoever writes it, never the message itself>", "pr_url": "<the PR's url for review_pr, else null>", "repo": "<a configured repo's name, else null>", "message": <the [n] of the ONE message that asks this, as numbered in the transcript above — null if no single message does>}. "task" = something to build or change in a repo; "review_pr" = a PR I was asked to look at; "reply" = a message I owe someone and have not sent; "other" = something only I can do by hand. Only what is mine to do — not what others said they would do, not what was merely discussed, nothing already done in the thread. My own messages are marked "(you)": a request that a later message of mine already answers is settled, not owed. A question I asked that nobody has answered yet is not a reply I owe — the thread is waiting on them, and chasing them for it is not mine to do. Usually {"items": []}. Reply with only the JSON object.