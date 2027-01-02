# sshgate

sshgate lets AI agents and their human use saved SSH servers, with the human deciding what the agents may do.

## Language

**Dev host**:
A saved server that runs a project's services so the workstation does not have to. Any server can be one; a project's configuration names it.
_Avoid_: dev server, secondary machine, node, worker

**Stack**:
The services of one project running on one **Dev host**, from one folder there. A project can have a Stack on several Dev hosts, but a Stack is never split between them.
_Avoid_: environment, cluster, deployment
