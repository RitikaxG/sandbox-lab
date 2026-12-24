# Which isolation level stops which problem? Cases 1-4 run at Read Committed and at Repeatable Read.
# Cases 5-6 (Repeatable Read): after error 40001, retry only the write, or the whole transaction from its read.
# Needs initdb, pg_ctl and psql on PATH. Starts its own throwaway Postgres and removes it at the end.
# Run: python3 isolation_levels.py
import os, shutil, subprocess, tempfile, threading, time

DIR = tempfile.mkdtemp(prefix="l2iso-")
DATA = os.path.join(DIR, "data")
PORT = "5434"
BASE = ["psql", "-X", "-h", DIR, "-p", PORT, "-U", "postgres", "-d", "postgres", "-qAt", "-v", "VERBOSITY=verbose"]


def one(sql):
    r = subprocess.run(BASE + ["-v", "ON_ERROR_STOP=1", "-c", sql], capture_output=True, text=True, check=True)
    return r.stdout.strip()


class Session:
    """One real psql session. After an error it sends nothing more until COMMIT (which then rolls back)."""

    def __init__(self, name, level):
        self.name, self.n, self.error = name, 0, None
        self.p = subprocess.Popen(BASE, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT, text=True, bufsize=1)
        self.do(f"BEGIN ISOLATION LEVEL {level};")

    def start(self, sql):
        self.n += 1
        mark, out = f"__done{self.n}__", []

        def read():
            for line in self.p.stdout:
                if line.strip() == mark:
                    return
                if not line.startswith("LOCATION"):
                    out.append(line.strip())

        th = threading.Thread(target=read, daemon=True)
        th.out, th.sql = out, sql
        self.p.stdin.write(f"{sql}\n\\echo {mark}\n")
        self.p.stdin.flush()
        th.start()
        return th

    def finish(self, th, note=""):
        th.join(20)
        if th.is_alive():
            raise RuntimeError(f"{self.name} still waiting: {th.sql}")
        text = " ".join(th.out)
        if "ERROR" in text:
            self.error = text
        print(f"    {self.name}: {th.sql:<66} -> {text or 'ok'} {note}")
        return th.out

    def do(self, sql):
        return self.finish(self.start(sql))

    def do_while_other_open(self, sql):
        """Send sql, report whether it waits; the caller finishes it after the other session commits."""
        th = self.start(sql)
        th.join(1.0)
        print(f"    {self.name}: {sql:<66} -> {'WAITING' if th.is_alive() else 'did not wait'}")
        return th

    def commit(self):
        self.do("COMMIT;")
        self.p.stdin.close()
        self.p.wait(5)


def counter(level):
    one("UPDATE users SET running = 1")
    read = "SELECT running FROM users WHERE id='u1';"
    a, b = Session("A", level), Session("B", level)
    x, y = int(a.do(read)[0]), int(b.do(read)[0])
    a.do(f"UPDATE users SET running = {x + 1} WHERE id='u1';")
    w = b.do_while_other_open(f"UPDATE users SET running = {y + 1} WHERE id='u1';")
    a.commit()
    b.finish(w, "(after A's COMMIT)")
    b.commit()
    return b, "counter = " + one("SELECT running FROM users")


ON_CALL = "SELECT name FROM doctors WHERE on_call ORDER BY name"


def off(name):
    return f"UPDATE doctors SET on_call = false WHERE name='{name}';"


def doctors_plain(level):
    one("UPDATE doctors SET on_call = true")
    a, b = Session("Alice", level), Session("Bob", level)
    x, y = a.do(ON_CALL + ";"), b.do(ON_CALL + ";")
    if len(x) >= 2:
        a.do(off("Alice"))
    if len(y) >= 2:
        b.do(off("Bob"))
    a.commit()
    b.commit()
    return b, "on call: " + (one(ON_CALL).replace("\n", ", ") or "NOBODY")


def doctors_for_update(level):
    one("UPDATE doctors SET on_call = true")
    a, b = Session("Alice", level), Session("Bob", level)
    a.do(ON_CALL + " FOR UPDATE;")
    b.do(ON_CALL + ";")
    w = b.do_while_other_open(ON_CALL + " FOR UPDATE;")
    a.do(off("Alice"))
    a.commit()
    seen = b.finish(w, "(after Alice's COMMIT)")
    if not b.error and len(seen) >= 2:
        b.do(off("Bob"))
    b.commit()
    return b, "on call: " + (one(ON_CALL).replace("\n", ", ") or "NOBODY")


def limit_of_three(level):
    one("TRUNCATE sandboxes; INSERT INTO sandboxes VALUES ('s1','u1'),('s2','u1')")
    count = "SELECT count(*) FROM sandboxes WHERE user_id='u1';"
    a, b = Session("A", level), Session("B", level)
    x, y = int(a.do(count)[0]), int(b.do(count)[0])
    if x < 3:
        a.do("INSERT INTO sandboxes VALUES ('s3','u1');")
    if y < 3:
        b.do("INSERT INTO sandboxes VALUES ('s4','u1');")
    a.commit()
    b.commit()
    return b, "sandboxes = " + one("SELECT count(*) FROM sandboxes")


def credits(level, reread):
    """Balance 10, A costs 3, B costs 4. B is refused, then retries: from the read, or only its old write."""
    one("UPDATE credits SET balance = 10")
    read = "SELECT balance FROM credits WHERE id='u1';"
    a, b = Session("A", level), Session("B", level)
    x, y = int(a.do(read)[0]), int(b.do(read)[0])
    a.do(f"UPDATE credits SET balance = {x - 3} WHERE id='u1';")
    w = b.do_while_other_open(f"UPDATE credits SET balance = {y - 4} WHERE id='u1';")
    a.commit()
    b.finish(w, "(after A's COMMIT)")
    b.commit()
    if not b.error:
        raise RuntimeError("B's first try was not refused, so there is nothing to retry")
    retry = Session("B retry", level)
    if reread:
        y = int(retry.do(read)[0])
    retry.do(f"UPDATE credits SET balance = {y - 4} WHERE id='u1';")
    retry.commit()
    return retry, "balance = " + one("SELECT balance FROM credits") + " (3 is right)"


def retry_write_only(level):
    return credits(level, reread=False)


def retry_from_read(level):
    return credits(level, reread=True)


BOTH, RR = ("READ COMMITTED", "REPEATABLE READ"), ("REPEATABLE READ",)
CASES = [("1 counter, plain SELECT", counter, BOTH), ("2 doctors, plain SELECT", doctors_plain, BOTH),
         ("3 doctors, FOR UPDATE", doctors_for_update, BOTH), ("4 limit of 3, plain count", limit_of_three, BOTH),
         ("5 retry only the write", retry_write_only, RR), ("6 retry from the read", retry_from_read, RR)]

try:
    subprocess.run(["initdb", "-D", DATA, "-U", "postgres", "-A", "trust"], check=True, stdout=subprocess.DEVNULL)
    subprocess.run(["pg_ctl", "-D", DATA, "-w", "-l", os.path.join(DIR, "pg.log"),
                    "-o", f"-p {PORT} -k {DIR} -c listen_addresses=''", "start"], check=True, stdout=subprocess.DEVNULL)
    print(one("SELECT version()"))
    one("CREATE TABLE users (id text PRIMARY KEY, running int NOT NULL); INSERT INTO users VALUES ('u1',1);"
        "CREATE TABLE doctors (name text PRIMARY KEY, on_call boolean NOT NULL);"
        "INSERT INTO doctors VALUES ('Alice',true),('Bob',true);"
        "CREATE TABLE credits (id text PRIMARY KEY, balance int NOT NULL); INSERT INTO credits VALUES ('u1',10);"
        "CREATE TABLE sandboxes (id text PRIMARY KEY, user_id text NOT NULL)")
    rows = []
    for name, case, levels in CASES:
        for level in levels:
            print(f"\nRUN {name} | {level}")
            second, final = case(level)
            rows.append((name, level, "40001" if second.error and "40001" in second.error else second.error or "none", final))
    print("\n" + "\n".join(f"{n:<28}{l:<18}last session's error: {e:<8}{f}" for n, l, e, f in rows))
finally:
    if os.path.exists(os.path.join(DATA, "postmaster.pid")):
        subprocess.run(["pg_ctl", "-D", DATA, "-m", "fast", "-w", "stop"], stdout=subprocess.DEVNULL)
    shutil.rmtree(DIR, ignore_errors=True)
