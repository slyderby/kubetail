# Security record — the user's own OpenAI-compatible server, 30 December 2026

**Subject:** a server at an address the user types becomes a provider a chat can send to, with an
optional key. The living model is [security-model.md](../security-model.md) (MODEL-36, MODEL-62 to
MODEL-65, CRED-16); the decision is the
[ADR](../../../../local-server/docs/adr/2026-12-30-dial-the-users-own-openai-compatible-server.md).
It is the host setting the [Ollama record](2026-12-01-ollama.md) left to a record of its own.

## What it changes

- **A new destination for a transcript, which the user names.** A send on one of its models goes to
  the saved address and nowhere else. A remote host receives the transcript, over plain HTTP unless
  the address is `https`. The form says so, and the provider's row names the address.
- **Nothing is sent until an address is saved.** An address with credentials in its authority, a
  query or a fragment is refused, and a stored one Kubetail cannot use reads as none
  (`TestAnEndpointIsDialedOnlyOnceItIsSet`, `TestAnEndpointKubetailCannotUseIsNone`).
- **The catalog read sends `GET <address>/models` alone**, with the key when one is saved.
- **A key never follows the address to another server.** Its keyring entry names the scheme, host
  and port it was typed for. A save that moves the address drops the key from memory and then from
  the keyring; an entry the keyring keeps never signs, and the next launch deletes it
  (`TestAnEndpointsKeyNeverFollowsItToAnotherServer`, `TestAKeyTheKeyringKeepsOnAMoveIsNeverSent`,
  `TestAKeySavedForAnotherServerIsDeletedAtLaunch`).
- **A short key is accepted, and redaction does not know it.** `safe` registers no value under 16
  bytes, since blanking a short word would blank it in ordinary text. No code logs the key; a
  command that prints it would show it.
- **Discovery logs no endpoint.** A failed read names its kind, a status or a wrong shape
  (`TestAnEndpointsReadErrorNamesNoEndpoint`). A failed turn's transport error can still name it,
  as any provider's does.

## What a script in the webview gains

It could already call every mutation and send a chat to any provider with a credential. Every one
of those was a vendor. It can now save an address of its choosing and send a chat there, so what a
chat holds could reach a server the attacker runs. The saved key does not go with it. The defence is
the one the model already rests on: no such script runs ([the webview](../security-model/webview.md)).

## What this record does not cover

The server itself. Its answers are model output, which Kubetail trusts no more than any vendor's: a
command it asks for waits on the user as any other does. What the server keeps of a chat is its
owner's to say.
