#!/usr/bin/env python3
"""lg2: a tiny libgit2 client (through pygit2) for GitDB's e2e suite (M3.T1).

    lg2.py init DIR
    lg2.py commit DIR FILE CONTENT MESSAGE          -> prints the new commit id
    lg2.py tag DIR NAME                              (lightweight tag on HEAD)
    lg2.py push DIR URL [--push-option=O]... REFSPEC...  (exit 1 with the reason when a ref is refused)
    lg2.py clone URL DIR
    lg2.py fetch DIR                                 (from origin)
    lg2.py rev-parse DIR REF
    lg2.py ls-remote URL                             -> "oid name" lines

Credentials come from the environment: LG2_TOKEN is the HTTPS password (user "git"), LG2_KEY
the SSH private key (with LG2_KEY.pub beside it). LG2_CA is the CA bundle for HTTPS. SSH host
keys are checked by libgit2 against $HOME/.ssh/known_hosts; an unverified host is refused.
"""
import os
import sys
import tempfile

import pygit2

SIG = pygit2.Signature("e2e", "e2e@example.com")


class Callbacks(pygit2.RemoteCallbacks):
    def __init__(self):
        super().__init__()
        self.rejected = {}

    def credentials(self, url, username_from_url, allowed_types):
        # libgit2 asks again after a refused credential; refuse rather than loop.
        self.asked = getattr(self, "asked", 0) + 1
        if self.asked > 1:
            raise ValueError("authentication failed")
        if allowed_types & pygit2.enums.CredentialType.SSH_KEY and os.environ.get("LG2_KEY"):
            key = os.environ["LG2_KEY"]
            return pygit2.Keypair(username_from_url or "git", key + ".pub", key, "")
        if allowed_types & pygit2.enums.CredentialType.USERPASS_PLAINTEXT and os.environ.get("LG2_TOKEN"):
            return pygit2.UserPass("git", os.environ["LG2_TOKEN"])
        return None

    def certificate_check(self, certificate, valid, host):
        if not valid:
            raise ValueError("unverified host %s" % host)
        return True

    def push_update_reference(self, refname, message):
        if message:
            self.rejected[refname] = message


def remote_for(repo, url):
    try:
        return repo.remotes["origin"] if url is None else repo.remotes.create_anonymous(url)
    except KeyError:
        return repo.remotes.create("origin", url)


def main(argv):
    if os.environ.get("LG2_CA"):
        pygit2.settings.set_ssl_cert_locations(os.environ["LG2_CA"], None)
    cmd, args = argv[1], argv[2:]
    if cmd == "init":
        pygit2.init_repository(args[0], initial_head="main")
    elif cmd == "commit":
        d, name, content, msg = args
        repo = pygit2.Repository(d)
        with open(os.path.join(d, name), "w") as f:
            f.write(content)
        repo.index.add(name)
        repo.index.write()
        tree = repo.index.write_tree()
        parents = [] if repo.head_is_unborn else [repo.head.target]
        oid = repo.create_commit("HEAD", SIG, SIG, msg, tree, parents)
        print(oid)
    elif cmd == "tag":
        repo = pygit2.Repository(args[0])
        repo.references.create("refs/tags/" + args[1], repo.head.target)
    elif cmd == "push":
        repo = pygit2.Repository(args[0])
        cb = Callbacks()
        opts = [a[len("--push-option="):] for a in args[2:] if a.startswith("--push-option=")]
        specs = [a for a in args[2:] if not a.startswith("--push-option=")]
        remote_for(repo, args[1]).push(specs, callbacks=cb, push_options=opts or None)
        if cb.rejected:
            for ref, msg in cb.rejected.items():
                print("rejected %s: %s" % (ref, msg))
            return 1
    elif cmd == "clone":
        pygit2.clone_repository(args[0], args[1], callbacks=Callbacks())
    elif cmd == "fetch":
        repo = pygit2.Repository(args[0])
        repo.remotes["origin"].fetch(callbacks=Callbacks())
    elif cmd == "rev-parse":
        repo = pygit2.Repository(args[0])
        print(repo.revparse_single(args[1]).id)
    elif cmd == "ls-remote":
        repo = pygit2.init_repository(tempfile.mkdtemp(prefix="lg2-"), bare=True)
        for head in repo.remotes.create_anonymous(args[0]).list_heads(callbacks=Callbacks()):
            print("%s %s" % (head.oid, head.name))
    else:
        print("unknown command %s" % cmd, file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv))
    except (pygit2.GitError, ValueError, KeyError) as e:
        print("error: %s" % e, file=sys.stderr)
        sys.exit(1)
