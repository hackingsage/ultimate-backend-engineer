"""The three questions. Each reads a snapshot once and gives exact numbers. Money is a Python integer, which has no limit."""

import uuid

import numpy as np

from analytics.files import Part, Snapshot

MOST_SIZES = 20_000_000
MOST_WAITING = 1_000_000  # accounts of files that busiest hasn't added up yet
LOW = 0xFFFFFFFF  # the lower 32 of 64 bits


class TooMuch(Exception):
    """The answer would need more memory than a question may take."""


# ANCHOR: total
def total(amounts: np.ndarray) -> int:
    """The exact sum. NumPy's own wraps around at 64 bits without a word. The sums of halves can't, up to 2^31 amounts, which are 16 GiB."""
    return (int((amounts >> 32).sum()) << 32) + int((amounts & LOW).sum())
# ANCHOR_END: total


def having(part: Part, column: str, word: str) -> np.ndarray:
    """For each row, whether it has this kind or currency."""
    words = part.kinds if column == "kind" else part.currencies
    return part.columns[column] == (words.index(word) if word in words else -1)


# ANCHOR: flow
def flow(s: Snapshot, currency: str, edges: list[int]) -> list[dict]:
    """How much money moved in each window, from one edge to the next."""
    windows = [{"start": start, "transfers": 0, "moved": 0, "deposits": 0, "deposited": 0} for start in edges[:-1]]
    for part in s.scan(edges[0], edges[-1], ["time", "kind", "currency", "amount"]):
        mine, amount = having(part, "currency", currency), part.columns["amount"]
        # A transfer has two events, so only the payer's counts. A deposit has only the receiver's.
        for kind, side, count, money in (("transfer", amount < 0, "transfers", "moved"), ("deposit", amount > 0, "deposits", "deposited")):
            rows = mine & side & having(part, "kind", kind)
            amounts = amount[rows]
            cuts = np.searchsorted(part.columns["time"][rows], edges)  # rows are sorted by time, so each window is one stretch
            for i in np.flatnonzero(np.diff(cuts)):
                windows[i][count] += int(cuts[i + 1] - cuts[i])
                windows[i][money] += abs(total(amounts[cuts[i] : cuts[i + 1]]))
    return windows
# ANCHOR_END: flow


# ANCHOR: sizes
def sizes(s: Snapshot, currency: str, start: int, end: int) -> dict:
    """How large transfers are. Each answer is an amount that occurred: the smallest that at least so many percent don't exceed."""
    found, count = [np.empty(0, np.uint64)], 0
    for part in s.scan(start, end, ["kind", "currency", "amount"]):
        amount = part.columns["amount"]
        amount = amount[having(part, "currency", currency) & having(part, "kind", "transfer") & (amount < 0)]
        count += len(amount)
        if count > MOST_SIZES:
            raise TooMuch(f"more than {MOST_SIZES:,} transfers. Ask for a shorter time")
        # -2^63 has no positive partner in int64, and stays as it is. Read without a sign, the same bits are 2^63.
        found.append(np.negative(amount).view(np.uint64))
    if not count:
        return {"count": 0, "min": None, "median": None, "p90": None, "p99": None, "max": None}
    amounts = np.concatenate(found)
    # Rounded up in whole numbers: 0.9 * n as a fraction could end just above the right rank.
    places = {name: max(-(-count * percent // 100), 1) - 1 for name, percent in
              {"min": 0, "median": 50, "p90": 90, "p99": 99, "max": 100}.items()}
    amounts.partition(sorted(set(places.values())))  # sorts only as much as these places need
    return {"count": count} | {name: int(amounts[place]) for name, place in places.items()}
# ANCHOR_END: sizes


# ANCHOR: busiest
def busiest(s: Snapshot, currency: str, start: int, end: int, by: str, limit: int) -> list[dict]:
    """The accounts with the most "transfers", or the most money "sent" or "received". Accounts without any aren't listed."""
    first = {"transfers": 0, "sent": 1, "received": 3}[by]
    files = []  # for each: its accounts, and their sums
    for part in s.scan(start, end, ["account", "kind", "currency", "amount"]):
        if not files or part.accounts is not files[-1][0]:  # another file, with another list
            if files and sum(len(accounts) for accounts, _ in files) > max(2 * len(files[0][0]), MOST_WAITING):  # or a year's files would fill the memory
                files = [add_up(files)]
            files.append((part.accounts, np.zeros((5, len(part.accounts)), np.int64)))
        sums = files[-1][1]  # transfers, and the upper and lower halves of money sent and received
        mine = having(part, "currency", currency)
        who, amount = part.columns["account"], part.columns["amount"]
        np.add.at(sums[0], who[mine & having(part, "kind", "transfer")], 1)
        for upper, rows in (1, mine & (amount < 0)), (3, mine & (amount > 0)):
            np.add.at(sums[upper], who[rows], amount[rows] >> 32)
            np.add.at(sums[upper + 1], who[rows], amount[rows] & LOW)
    if not files:
        return []

    ids, sums = add_up(files)
    sums[1:3] *= -1
    # Now what the lower halves have too much goes up, so that comparing the upper half first is right.
    sums[[1, 3]] += sums[[2, 4]] >> 32
    sums[[2, 4]] &= LOW
    upper, lower = sums[first], sums[first + 1] if first else np.zeros(len(ids), np.int64)
    order = np.lexsort((-lower, -upper))  # keeps equal ones in the order of their ids
    order = order[(upper[order] > 0) | (lower[order] > 0)][:limit]
    return [
        {"account": str(uuid.UUID(bytes=ids[i : i + 1].tobytes())), "transfers": transfers,
         "sent": (sent << 32) + sent_low, "received": (received << 32) + received_low}
        for i, (transfers, sent, sent_low, received, received_low) in zip(order, sums[:, order].T.tolist())
    ]


def add_up(files: list) -> tuple:
    """The same account has another number in each file. This makes one list of accounts, with their sums."""
    ids, place = np.unique(np.concatenate([accounts for accounts, _ in files]), return_inverse=True)
    sums = np.zeros((5, len(ids)), np.int64)
    for i, column in enumerate(np.concatenate([part for _, part in files], axis=1)):
        np.add.at(sums[i], place, column)
    return ids, sums
# ANCHOR_END: busiest
