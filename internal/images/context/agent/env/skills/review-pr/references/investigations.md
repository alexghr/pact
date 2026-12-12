# Investigations

Pick the investigation that answers the question about the changed code. Start
from the changed symbols and expand only as far as needed. These are methods,
not checklists; skip those that do not apply.

## Design and behavior

| Changed shape | Work to do | Evidence to return |
| --- | --- | --- |
| Behavior or state transition | Compare intended and actual behavior for normal inputs and meaningful boundary or error cases. Follow outputs, state changes, and effects on callers. | Expected versus actual for a concrete input or transition. |
| New API, wrapper, or moved logic | Follow arguments from changed callers through the API to the operation. Identify which side chooses behavior, builds low-level inputs, and owns cleanup. | A caller → API → operation trace with the responsibility at each step. |
| Another transport, resource setup, or helper | Search for the same operation and compare the closest implementation, including lifetime, cancellation, and errors. | Both implementations and the shared responsibility or material difference. |
| New guard, validation, or matching logic | Trace the value's source, the contract it must satisfy, and what follows the check. Check whether another layer already enforces it. | The guard, contract source, and a concrete input it accepts or rejects. |
| A decision made before forwarding or execution | Follow the same input through interpretation, decision, and execution. | An input → decision → executed-action trace, with a payload when it distinguishes the interpretations. |

Imports do not establish ownership, and similar names do not establish
equivalent behavior. Trace a specific match or miss through matching logic
rather than judging syntax.

## Tests

For each changed test, name the application failure it would catch. Trace the
stimulus, the real operation or substitute, and the observation, and decide
whether the observation protects external behavior or restates how the code is
written. Compare overlapping tests by failure mode: distinct layers can protect
distinct contracts, and differently named tests can protect the same thing.
Judge a missing test against a specific changed failure mode. Policies on test
doubles, integration scope, and location belong to the repository.

## Documentation

For changed CLI behavior, configuration, defaults, or limitations, establish the
before/after contract, search docs for affected commands, fields, and claims,
and compare. For a changed paragraph, identify its reader and the action it
supports, and check it against the repository's audience rules. For a protocol
or payload example, compare it with the producer and consumer code. A code
change can leave the documented contract unchanged.

## Worker results

Return to the coordinator:

- the questions investigated, each with key locations and a short answer,
  including clean results; group inapplicable patterns with one reason;
- candidate findings with location, evidence, consequence, suggested change,
  and pattern ID when applicable;
- anything you could not establish, and executions you need the coordinator
  to run.

"Looks good" without a trace or comparison is not evidence.
