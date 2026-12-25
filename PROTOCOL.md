# OpenADR 3 protocol introduction

For readers who do not know OpenADR yet. It explains the words and the shape
of the protocol that the other documents of `go-openadr` assume. It does not
replace the OpenADR specification.

## What it is

OpenADR, Open Automated Demand Response, lets a utility or an aggregator tell
its customers' equipment about prices, grid limits and requests to use less
or more power. A battery, a charger or a heat pump can then react without a
person in between. The OpenADR Alliance publishes it.

Version 3 is a plain web interface with JSON. It has the same purpose as
OpenADR 2.0, which used XML, and is not compatible with it.

OpenADR says what the grid needs and not how the equipment should react: the
customer's side decides that.

`go-openadr` implements all three roles; [LIMITATIONS.md](LIMITATIONS.md)
lists what it does not do.

## Roles and data model

| Role | What it does |
|---|---|
| **VTN**, virtual top node | the server: stores everything and decides who may see what |
| **BL**, business logic | the utility's application: creates programs and events, reads reports |
| **VEN**, virtual end node | the customer's side: reads events, controls the equipment, sends reports |

BL and VEN are both clients of the VTN and never talk to each other directly.

| Object | What it holds |
|---|---|
| Program | an offer, such as a tariff |
| Event | values over time for a program: prices, limits |
| Report | what a VEN sends back, such as metered use |
| VEN, resource | a customer, and a piece of equipment there |
| Subscription | the wish to be told of changes |

An event has **intervals**, and each interval has **payloads**: a type and
its values. Type `PRICE` with 0.17 in the interval from 14:00 to 15:00 is the
price in that hour. A **target** limits an event to some of the VENs.

## On the wire

```text
TCP
  └─ TLS
       └─ HTTP        GET, POST, PUT, DELETE
            └─ JSON        programs, events, reports, ...
```

| Layer | Role | Package |
|---|---|---|
| Objects | the types and their JSON | `openadr` (module root) |
| Clients | VEN and BL | `client` |
| Server | the VTN | `server`, `auth` |
| Notifications | webhook, MQTT, WebSocket | `notification/…` |
| Local network | finding a VTN with DNS-SD | `discovery` |
| Intervals | an event as a table of times and values | `timeline` |

The specification comes with an OpenAPI file that describes every request.

## A typical exchange

```mermaid
sequenceDiagram
    participant B as Business logic
    participant T as VTN
    participant V as VEN
    B->>T: get a token, POST program "dynamic tariff"
    B->>T: POST event: tomorrow's 24 prices
    V->>T: get a token, GET events of the program
    T-->>V: event with 24 intervals
    Note over V: charges the battery in the cheap hours
    V->>T: POST report: energy used
    B->>T: GET reports
    T-->>B: report
```

The VEN asks again from time to time, or it subscribes and is told: the VTN
calls a **webhook** of the VEN or publishes to an **MQTT** broker. This
library also offers WebSockets, which are not in the specification.

## Terms

| Term | Meaning |
|---|---|
| Demand response | changing the use of power because the grid or the price asks for it |
| Interval | a period of an event, with its own values |
| Payload type | what a value means: `PRICE`, `SIMPLE`, `USAGE`, ... |
| Payload descriptor | units and currency of a payload type |
| Target | the condition that selects who an event is for |
| Report descriptor | the part of an event that asks for a report |
| Scope | a right in the client's token, such as reading everything or writing reports |
| Aggregator | a company that bundles many small customers |

## Security

OpenADR 3 uses what the web uses: TLS for the connection and **OAuth 2**
tokens for identity. A client exchanges its ID and secret for a token with a
limited life, and the token's scopes say what it may do. The VTN has to make
sure that one VEN does not see what belongs to another. A webhook makes the
VTN call an address that a client supplied, so a VTN should limit where it
connects. [SECURITY.md](SECURITY.md) has the settings of this library.

## What to read next

- [README.md](README.md): install, a VEN and a VTN
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- [docs/CONFORMANCE.md](docs/CONFORMANCE.md): the operations, one by one
- the specification, [free to download](https://www.openadr.org/specification);
  its User Guide is a good start
