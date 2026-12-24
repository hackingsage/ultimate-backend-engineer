"""Signatures: against published values, and everything that must not pass."""

import unittest

from webhooks import sign

# From the tests of Standard Webhooks' own libraries: test_sign_function in libraries/python/tests/test_webhooks.py, and TestWebhookSign in
# libraries/go/webhook_test.go, https://github.com/standard-webhooks/standard-webhooks
# ANCHOR: published
SECRET = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
ID = "msg_p5jXN8AQM9LWM0D4loKWxJek"
TIME = 1614265330
BODY = b'{"test": 2432232314}'
SIGNATURE = "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="
# ANCHOR_END: published

OTHER = sign.secret(b"m" * 32, "other", 1)


def signed(**changes) -> dict[str, str]:
    given = {"webhook-id": ID, "webhook-timestamp": str(TIME), "webhook-signature": SIGNATURE}
    return given | {k.replace("_", "-"): v for k, v in changes.items()}


class SignTest(unittest.TestCase):
    def refused(self, headers, body=BODY, now=TIME, reason=""):
        with self.assertRaisesRegex(sign.BadSignature, reason):
            sign.verify(headers, body, SECRET, now)

    def test_published_example(self):
        self.assertEqual(sign.headers(ID, TIME, BODY, [SECRET]), signed())
        self.assertEqual(sign.verify(signed(), BODY, SECRET, TIME), ID)

    def test_changed_calls_are_refused(self):
        self.refused(signed(), body=BODY + b" ", reason="no signature")
        self.refused(signed(webhook_id=ID + "x"), reason="no signature")
        self.refused(signed(webhook_timestamp=str(TIME + 1)), reason="no signature")
        self.refused(sign.headers(ID, TIME, BODY, [OTHER]), reason="no signature")

    def test_time(self):
        for now in (TIME - 300, TIME + 300):
            self.assertEqual(sign.verify(signed(), BODY, SECRET, now), ID)
        for now in (TIME - 301, TIME + 301):
            self.refused(signed(), now=now, reason="too old")

    def test_two_signatures_during_a_rotation(self):
        both = sign.headers(ID, TIME, BODY, [OTHER, SECRET])
        self.assertEqual(len(both["webhook-signature"].split(" ")), 2)
        for secret in (OTHER, SECRET):
            self.assertEqual(sign.verify(both, BODY, secret, TIME), ID)
        # As in the libraries' test_malformed_signatures_are_skipped.
        mixed = signed(webhook_signature=f"v1 v1,not-base64! v1,a,b v2a,xyz  {SIGNATURE}")
        self.assertEqual(sign.verify(mixed, BODY, SECRET, TIME), ID)

    def test_garbage_never_crashes(self):
        for name in signed():
            missing = signed()
            del missing[name]
            self.refused(missing)
            for value in ("", " ", ",", "v1,", "v1", "é", "\udcff", "\ud800", "\x00", "²", "٣", "-1", "1e9", "9" * 5000, "a.b", SIGNATURE[3:], "v2" + SIGNATURE[2:]):
                with self.subTest(name=name, value=value[:20]):
                    self.refused(signed() | {name: value})

    def test_a_dot_cannot_move_the_border(self):
        # Without the rule about dots, this real signature would also fit a call with another id, time and body.
        body = b"1614265331.{}"
        real = sign.headers("a", TIME, body, [SECRET])
        moved = real | {"webhook-id": f"a.{TIME}", "webhook-timestamp": "1614265331"}
        self.refused(moved, body=b"{}", reason="webhook-id")
        with self.assertRaises(ValueError):
            sign.headers("a.1", TIME, BODY, [SECRET])

    def test_secrets(self):
        master = b"k" * 32
        first = sign.secret(master, "0197-a", 1)
        self.assertEqual(first, sign.secret(master, "0197-a", 1))
        self.assertEqual(len(sign.key(first)), 32)
        others = {sign.secret(master, "0197-a", 2), sign.secret(b"j" * 32, "0197-a", 1), sign.secret(master, "0197-a1", 1), sign.secret(master, "0197-a", 11)}
        self.assertEqual(len(others | {first}), 5)
        for bad in ("", "whsec_", "whsec_!!!", "whsec_abc"):
            with self.subTest(bad), self.assertRaises(ValueError):
                sign.key(bad)
