"""Exercise the protocol path from upstream text patches to client SSE."""

import json
import unittest
from unittest.mock import patch

from services.protocol import conversation, openai_v1_chat_complete
from utils.helper import sse_json_stream


def upstream_patches(*chunks):
    for chunk in chunks:
        yield json.dumps({"o": "append", "p": "/message/content/parts/0", "v": chunk})
    yield "[DONE]"


class GenUIStreamProtocolTests(unittest.TestCase):
    def test_chart_and_list_reach_client_and_stop_once(self):
        payloads = upstream_patches(
            '开头{#ea',
            'ch [{label:"A"}] as x}{x.label}{/each}{#each ["甲","乙"] as x}',
            '<pressable>{x}</pressable>{/each}末尾<te',
            'xt>。</text>',
        )
        with (
            patch.object(conversation, "OpenAIBackendAPI") as backend,
            patch.object(conversation.account_service, "mark_text_used"),
        ):
            backend.return_value.stream_conversation.return_value = payloads
            chunks = openai_v1_chat_complete.stream_text_chat_completion(
                backend.return_value, [{"role": "user", "content": "列表"}], "auto",
            )
            lines = list(sse_json_stream(chunks))

        self.assertEqual(lines[-1], "data: [DONE]\n\n")
        choices = [json.loads(line[6:])["choices"][0] for line in lines[1:-1]]
        self.assertEqual([c["delta"].get("content") for c in choices[:-1]], ["开头", "甲\n乙末尾", "。"])
        self.assertEqual(choices[-1]["finish_reason"], "stop")
        backend.return_value.close.assert_called_once()

    def test_done_flushes_unclosed_list_without_repeating_prefix(self):
        events = list(conversation.iter_conversation_payloads(upstream_patches(
            "开头", "{#each [1] as x}<text>{x}</text>剩余正文",
        )))
        self.assertEqual([e["delta"] for e in events if "delta" in e], ["开头", "剩余正文"])
        self.assertEqual(events[-1]["type"], "conversation.done")
        self.assertEqual(events[-1]["text"], "开头剩余正文")
