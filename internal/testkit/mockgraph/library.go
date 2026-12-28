// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package mockgraph

import (
	"net/http"
	"strings"
)

// The names of the services of a Library, by which the supergraph has them.
const (
	Books  = "books"
	Loans  = "loans"
	People = "people"
)

// Library are the services of a library by their names. The books are 1, "Notes", of
// Ada, 2, "Compilers", of Grace, and 3, "Tales", of nobody; Ada is the member p1 and
// Grace p2. Grace has the loan l1 of book 1, which is overdue, and Ada l2 of book 2.
//
// Books has the books, with the names of their authors, Loans who has them, and how
// much it costs to send one, which it works out of the weight and the size that Books
// knows, and People the members. A mutation returns what it would have made, and keeps
// nothing.
type Library map[string]*Service

// NewLibrary returns the services of the library.
func NewLibrary() Library {
	return Library{Books: books(), Loans: loans(), People: people()}
}

// version is what each service says of itself.
const version = "1"

// book returns the book isbn, nil for one that there is not.
func book(isbn any) Object {
	b := Object{TypeName: "Book", "isbn": isbn}
	switch isbn {
	case "1":
		b["title"], b["weight"], b["size"], b["author"] = "Notes", 400, size(20, 12), author("p1")
		b["place"] = Object{TypeName: "Place", "hall": "A", "shelf": 3}
	case "2":
		b["title"], b["weight"], b["size"], b["author"] = "Compilers", 900, size(24, 17), author("p2")
		b["place"] = Object{TypeName: "Place", "hall": "B", "shelf": 1}
	case "3":
		b["title"], b["weight"], b["size"], b["author"] = "Tales", nil, nil, nil
		b["place"] = Object{TypeName: "Place", "hall": "A", "shelf": 4}
	default:
		return nil
	}
	return b
}

// size returns the size of a book.
func size(height, width int) Object {
	return Object{TypeName: "Size", "height": height, "width": width}
}

// author returns the member id as Books knows them.
func author(id string) Object {
	return Object{TypeName: "Person", "id": id, "name": names()[id]}
}

// names returns the names of the members by their ids.
func names() map[string]string { return map[string]string{"p1": "Ada", "p2": "Grace"} }

// books returns the service of the books.
func books() *Service {
	return &Service{
		Query: Object{
			TypeName:  "Query",
			"version": version,
			"book":    Field(func(c Call) any { return book(c.Arguments["isbn"]) }),
			"books": Field(func(c Call) any {
				list := []any{book("3"), book("2"), book("1")}
				if n, ok := c.Arguments["take"].(float64); ok {
					list = list[:min(len(list), max(0, int(n)))]
				}
				return list
			}),
			"search": Field(func(Call) any { return []any{book("1"), author("p2")} }),
		},
		Mutation: Object{
			TypeName: "Mutation",
			"addBook": Field(func(c Call) any {
				b, _ := c.Arguments["book"].(map[string]any)
				if b["title"] == "" {
					return &Error{Message: "a book has a title", Extensions: map[string]any{"code": "NO_TITLE"}}
				}
				return Object{TypeName: "Book", "isbn": b["isbn"], "title": b["title"]}
			}),
		},
		Entities: map[string]func(map[string]any) Object{
			"Book": func(r map[string]any) Object { return book(r["isbn"]) },
		},
		Kinds: map[string][]string{"Item": {"Book"}, "Hit": {"Book", "Person"}},
	}
}

// loan returns the loan id, of the book isbn to the member to.
func loan(id string, isbn, to any) Object {
	return Object{
		TypeName: "Loan", "id": id, "due": "2026-10-01", "book": lent(map[string]any{"isbn": isbn}), "borrower": borrower(to),
	}
}

// open returns the loans that belongs says yes to, by their books and members.
func open(belongs func(isbn, to string) bool) []any {
	out := []any{}
	for _, l := range [...][3]string{{"l1", "1", "p2"}, {"l2", "2", "p1"}} {
		if belongs(l[1], l[2]) {
			out = append(out, loan(l[0], l[1], l[2]))
		}
	}
	return out
}

// lent returns what Loans knows of the book in the representation r. To send it costs
// a cent for each gram and ten for each centimeter of its height.
func lent(r map[string]any) Object {
	isbn := r["isbn"]
	return Object{
		TypeName: "Book", "isbn": isbn, "rating": 4.5, "wear": "USED",
		"loans": Field(func(c Call) any {
			if c.Arguments["open"] == false {
				return []any{}
			}
			return open(func(of, _ string) bool { return of == isbn })
		}),
		"postage": Field(func(c Call) any {
			weight, known := r["weight"].(float64)
			if !known {
				return nil
			}
			if size, ok := r["size"].(map[string]any); ok {
				height, _ := size["height"].(float64)
				weight += 10 * height
			}
			if c.Arguments["express"] == true {
				weight *= 2
			}
			return weight
		}),
	}
}

// borrower returns what Loans knows of the member id.
func borrower(id any) Object {
	return Object{TypeName: "Person", "id": id, "loans": Field(func(Call) any {
		return open(func(_, to string) bool { return to == id })
	})}
}

// loans returns the service of the loans.
func loans() *Service {
	return &Service{
		Query: Object{
			TypeName: "Query", "version": version,
			"overdue": Field(func(Call) any { return []any{loan("l1", "1", "p2")} }),
		},
		Mutation: Object{
			TypeName: "Mutation",
			"lend":   Field(func(c Call) any { return loan("l3", c.Arguments["isbn"], c.Arguments["to"]) }),
		},
		Entities: map[string]func(map[string]any) Object{
			"Book":   lent,
			"Person": func(r map[string]any) Object { return borrower(r["id"]) },
			"Loan": func(r map[string]any) Object {
				for _, l := range open(func(string, string) bool { return true }) {
					if l, ok := l.(Object); ok && l["id"] == r["id"] {
						return l
					}
				}
				return nil
			},
		},
	}
}

// member returns what People knows of the member id, nil for a stranger.
func member(id any) Object {
	of, _ := id.(string)
	name, ok := names()[of]
	if !ok {
		return nil
	}
	return Object{
		TypeName: "Person", "id": id, "name": name, "email": strings.ToLower(name) + "@library.example", "phone": "555-0100",
	}
}

// Me is the member whose bearer token is in the Authorization field of a request: the
// token is their id. It is empty for a request without one.
func Me(h http.Header) string {
	id, _ := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	return id
}

// people returns the service of the members.
func people() *Service {
	return &Service{
		Query: Object{
			TypeName: "Query", "version": version, "audit": "nobody may see this",
			"me": Field(func(c Call) any { return member(Me(c.Header)) }),
		},
		Entities: map[string]func(map[string]any) Object{
			"Person": func(r map[string]any) Object { return member(r["id"]) },
		},
	}
}
