# How to Read This Book

Imagine I'm sitting next to you with the code open on a shared screen. I'll show you something, ask you what you
think happens next, and *then* explain. Those pauses are deliberate. Predicting, and sometimes being wrong, is where
most of the learning happens.

## The boxes you'll see

> [!IMPORTANT]
> **Pause and predict**
>
> A question for *you*, before I give the answer. Say your answer out loud or write it down. Mine follows right after.

> [!WARNING]
> **Common mistake**
>
> Something that bites almost everyone the first time.

> [!NOTE]
> **What could be different**
>
> Every design decision has alternatives. These boxes say what else we could have done and why we didn't. In
> interviews and design reviews, this is the part people care about.

> [!TIP]
> **Try it**
>
> A command to run *right now*.

Each chapter ends with **exercises**. Their solutions are folded away:

<details>
<summary><b>Solution (click to expand)</b></summary>

Give an exercise at least 15 minutes before you open this. The struggle is what makes the answer stick.

</details>

## How to work through a chapter

1. Keep the source file open next to the chapter. The line at the top says which one.
2. Run every "Try it" box.
3. Do at least the first two exercises.
4. Write three sentences in your own words: what you learned, and one thing you're still unsure about.

> [!TIP]
> **Break things on purpose**
>
> The fastest way to learn why a line exists is to delete it and run the tests. The project is under git, so
> `git checkout -- .` brings everything back.

## Conventions

- Commands are written for **Windows PowerShell 5.1**, the one that comes with Windows. On Linux and macOS most are the same, with `curl` instead of
  `curl.exe` and `export NAME=value` instead of `$env:NAME = "value"`.
- Money is always a whole number of the smallest unit. `250` means ₹2.50.
- A numbered name such as RFC 9457 is an internet standard. The [reading list](../appendix/reading.md) has the links.
