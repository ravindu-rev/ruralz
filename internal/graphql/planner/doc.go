// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package planner plans the operations of clients across the subgraphs of a
// supergraph, and runs the plans (docs/architecture/07-multi-protocol.md
// "Supergraph"). It is the one package that has the engine, graphql-go-tools
// (docs/adr/0012-graphql-engine-graphql-go-tools.md), and has no type of it in
// its API, so the checks of a Bundle use it as well as the Gateway.
//
// # Graphs
//
// Open reads the text of a supergraph, and returns a Graph or what is wrong
// with the text. For a large one that takes a second, and many times the
// memory of the text. A Graph depends on nothing else, so one serves the
// checks of a Bundle and every Route that pins the text. Those checks know it
// as a graphql.Federation: Graph.Mapping compares its subgraphs with those that
// a Route maps, Graph.Check says whether an operation of the Bundle can run, and
// Graph.Types has the types of what one answers.
//
// The engine reads nothing that a client or an operator wrote. The schemas
// and the operations it gets are those that package supergraph writes, so how
// it reads a document decides nothing.
//
// # Plans
//
// Planner.Plan checks an operation, takes its plan from the Cache or makes
// one, and returns both with the values of the request as a Call. The engine
// plans with the subgraphs that the operation can need; where that gives no
// right plan, once more after it is settled which subgraph to ask for a field
// that several resolve differently, and at last with all subgraphs.
//
// The engine says nothing of what it cannot plan rightly: it can leave a field
// out, take one for provided that is not, or ask for an entity by what is no
// key of it. So no plan is used before it is shown to be right. The proof goes
// through the result, place by place, and shows for each object type that the
// result has the fields the operation selects, that a request gives each of
// them in time, and that every request has what the subgraph needs for it. An
// operation without such a plan is refused, and the cause says what is wrong
// with the last one.
//
// The engine has no bound on its work. A meter counts what it asks of the
// configuration of the subgraphs, over all attempts at one operation, and
// stops it past a number of steps or of fields, and once the request is over.
// The requests of a plan, the steps of the proof, the operations that are
// planned at a time and the memory of the plans are bounded too. A refusal is
// kept as a plan is, for it takes as long to find.
//
// # Running a plan
//
// All requests with one operation share its Plan, so nothing may write into
// it. A Call has what is of one request, the values. The variables go into the
// requests as the texts that they are: the engine would read them into a tree
// of some forty times their size, and send null for one that has no value.
//
// Ruralz writes and sends the requests itself, by the Leg of the subgraph, and
// reads the answers. The engine says when a request goes and which entities it
// is for, joins the data of the answers, and writes the data of the result.
// Call.Resolve makes the result of a query or a mutation. Call.Subscribe makes
// one for each event of a subscription: it begins with the data of the event,
// and the requests of the plan add what other subgraphs have.
//
// # Slots and memory
//
// A Resolver has slots, and each stands for one result that is being made. The
// result takes it before its first request goes to a subgraph, and gives it
// back once all of it is in memory. The wait for the subgraphs is in that, and
// the client is not: nothing here writes to one. The caller gets a finished
// Result, with no slot held, and may take as long to send it as the client
// takes to read it. An event of a subscription takes a slot as a query does,
// and the wait for the next event holds none.
//
// The caller hands over a graphql.Budget that is for the result alone. The
// bound of it is the most that the result may have, and its Memory reserves
// what the result takes, each part before it is made and as large as it is in
// the heap, so a text is as large as the array that it stands in:
//
//   - The texts of the answers, as they come. With that of the event they may
//     have as many bytes together as the result itself.
//   - What they become: the values that the engine reads them into, and what
//     the requests for entities say of these. That is some times the texts, and
//     at most four times what the result may have, the bound of every decoded
//     body.
//   - The errors that the engine writes for values that are missing or do not
//     fit their field. Behind the requests of each plan is a step of Ruralz's
//     own that has the data as the engine does next: it goes through that in the
//     same way, counts these errors, and ends the operation where they alone are
//     more than the result may have.
//   - The result, until the Budget is freed. The others go back with the slot.
//
// An entity is counted for each object of the result that it stands for. The
// engine has its values once, but goes through all places of the result, and a
// few small answers can make millions of those: a list of a thousand times the
// one object, which has such a list itself. What the engine knows an entity by
// is a number, and the text that the number stands for is only in a request:
// the engine would have more copies of it than anyone counts.
//
// Past a bound the operation ends with the code of the Budget, and without
// memory with the error of the Memory: the requests that are underway are over,
// no other is sent, and nobody gets a part of the result. No order in which the
// subgraphs answer makes a difference to that. The memory is given back here
// wherever there is no Result: for an error, for a request that is over, for a
// panic of a transport. Once there is one, the caller of Resolve frees the
// Budget when it is sent or the client is gone, and Subscribe frees it whenever
// next returns.
//
// So a Leg neither bounds nor reserves an answer. One that opens subscriptions
// holds each event while next has it. The Budget of the request, which
// Planner.Plan has, holds the texts of the requests. The plan is in the Memory of
// the Cache while any request runs it, once for all of them: the Cache can let go
// of a plan that is in use. In neither is what the engine has of its own for a
// result however large that is, less than 16 KiB (target).
//
// # Errors
//
// A subgraph that fails does not end the operation. The result has an error
// for it, and no value where the subgraph had one to give. The words of the
// subgraph never come to the engine, which has another rule for each way that
// they can take. One rule here decides what a client sees of an error that a
// subgraph has sent, be it in the answer to a request, in an event, or as the
// end of a subscription: its message, its path and its code. Result.Causes has
// for the log what the client does not see.
//
// There is one error for each place in the result. A field that cannot be null
// and has no value gets none where the request that was to give it has one.
// An error in a list that is the item of another makes that list null, as any
// other: the engine panics there, so the step behind the requests has put null
// in the data, and the error is one of Ruralz's own.
// And no request says that a value is null where it may be missing for an
// error: a subgraph would work out a wrong value from that.
//
// # What operations do not share
//
// Operations share their plans and nothing else. Each request to a subgraph,
// each subscription there and each result is of one operation, whoever asks for
// the same at that moment.
//
// The engine would share all three. It finds what is underway by a hash of 64
// bits, over the place of the subgraph, the request, and a hash of the headers
// that it is given, and does not compare the requests. So the second of two
// clients gets what the credentials of the first may see: the engine knows no
// credentials, for the transport of a Leg sets them. To give it a hash of them
// is not enough. The function has no secret, and is not made to resist anyone
// who looks for two inputs of one hash, and a client chooses the variables in
// its requests: it can look for some that have the hash of a request of
// somebody else.
//
// That is why no other package makes the context with which the engine runs a
// Call, so none can forget what is in it. It turns off that requests and
// results are shared. It also has 64 random bits in the place of the hash of
// the headers, others for each result, which no client can know or choose:
// they keep apart what those options do not name, such as subscriptions, and
// what another function of the engine may share. The engine's registry of
// subscriptions is not used at all, and neither is its client for them, which
// has one connection for many.
//
// Within an operation, requests that ask one subgraph for the same at the same
// place are joined when it is planned, by comparing all of them, and entities
// that are equal in one request are one there, by comparing their texts.
// Requests that come out equal only by their values are not: Plan.Requests is
// how many there are whatever the values.
//
// # Concurrency
//
// A Graph, a Planner, a Plan, a Cache and a Resolver are safe for concurrent
// use. A Call belongs to its request, and so does a Result.
package planner
