"""Minutes, hours and days as people in a time zone see them. All times are microseconds since 1970 in UTC."""

from datetime import UTC, datetime, timedelta
from typing import Literal
from zoneinfo import ZoneInfo

EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
MINUTE = 60_000_000


# ANCHOR: edges
def edges(start: int, end: int, step: Literal["minute", "hour", "day"], zone: ZoneInfo) -> list[int]:
    """Where each window begins, and at last the end. The first and the last window are cut off at start and end."""

    def window(at: int) -> object:
        """What a clock on the wall says, without the part that's smaller than the window."""
        local = (EPOCH + timedelta(microseconds=at)).astimezone(zone)
        # When clocks go back, the same hour comes twice. The difference to UTC tells them apart. A day just gets longer.
        return local.date() if step == "day" else (local.hour, local.utcoffset())

    # shortcut: looks at the clock every 15 minutes. Since 2012, all zones but one (Casey in Antarctica, in 2022) changed only then, and
    # differ from UTC by such steps. Look every minute if older times matter. Then 1,500 days take 15 times as long.
    stride = MINUTE if step == "minute" else 15 * MINUTE
    found, before = [start], window(start)
    for at in range(start - start % stride + stride, end, stride):
        now = at if step == "minute" else window(at)
        if now != before:
            found.append(at)
        before = now
    return [*found, end]
# ANCHOR_END: edges
