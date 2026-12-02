Today is {today}.

{people}

For each person above, write what they are working on. Reply with ONE line of JSON per person and nothing else:
{"p":"<their tag, e.g. P1>","headline":"<one sentence, under 25 words>","items":[{"title":"<the work, under 10 words>","summary":"<one or two sentences: what they are doing on it and where it stands>","refs":["<a reference from their records>"]}]}
At most {max_items} items per person, the most current first. A person whose records show no real work gets "items": [].